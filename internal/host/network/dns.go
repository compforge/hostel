package network

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"syscall"
	"time"

	"codeberg.org/miekg/dns"
	"github.com/qiankunli/hostel/protocol"
)

// dnsForwarder preserves the carrier's DNS (including Docker's loopback DNS)
// without exposing its network namespace to isolated processes. All requests are
// bounded by a common concurrency limit and timeout; this is not a DNS cache.
type dnsForwarder struct {
	monitor    DNSMonitor
	ports      *PortManager
	owner      string
	allocation *PortAllocation
	policy     *policyControl
	address    string
	upstreams  []string
	udp        *net.UDPConn
	tcp        net.Listener
	slots      chan struct{}
	stop       context.CancelFunc
	wg         sync.WaitGroup
}

func newDNSForwarder(address string, upstreams []string) *dnsForwarder {
	return &dnsForwarder{address: net.JoinHostPort(address, "53"), upstreams: upstreams, slots: make(chan struct{}, 64)}
}
func (d *dnsForwarder) Start() error {
	if err := d.bindListeners(); err != nil {
		return err
	}
	d.monitor.settings = DNSSettings{Listen: d.address, Upstreams: d.upstreams, ConcurrencyLimit: cap(d.slots), TimeoutMS: dnsTimeout.Milliseconds()}
	d.monitor.setState(protocol.DNSListening)
	ctx, cancel := context.WithCancel(context.Background())
	d.stop = cancel
	d.wg.Add(2)
	go func() { defer d.wg.Done(); d.serveUDP(ctx) }()
	go func() { defer d.wg.Done(); d.serveTCP(ctx) }()
	return nil
}

// DNS policy publishes one address for both protocols. Keep TCP bound while
// acquiring UDP so that a successful candidate is owned continuously.
func (d *dnsForwarder) bindListeners() error {
	addr, err := net.ResolveUDPAddr("udp4", d.address)
	if err != nil {
		return err
	}
	attempts := 1
	if addr.Port == 0 {
		const maxCandidates = 16
		attempts = maxCandidates
		if d.ports != nil {
			attempts = min(attempts, d.ports.last-d.ports.first+1)
		}
	}

	for range attempts {
		var tcp net.Listener
		var allocation *PortAllocation
		if d.ports != nil {
			allocation, tcp, err = d.ports.Listen(d.owner, d.address)
		} else {
			tcp, err = net.Listen("tcp4", d.address)
		}
		if err != nil {
			return fmt.Errorf("network: DNS TCP: %w", err)
		}
		candidate := *addr
		candidate.Port = tcp.Addr().(*net.TCPAddr).Port
		var udp *net.UDPConn
		udp, err = net.ListenUDP("udp4", &candidate)
		if err == nil {
			d.tcp, d.udp, d.allocation = tcp, udp, allocation
			d.address = udp.LocalAddr().String()
			return nil
		}
		if allocation != nil {
			if releaseErr := allocation.Release(); releaseErr != nil {
				return fmt.Errorf("network: release DNS TCP: %w", errors.Join(err, releaseErr))
			}
		} else {
			_ = tcp.Close()
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			break
		}
	}
	return fmt.Errorf("network: DNS UDP: %w", err)
}

func (d *dnsForwarder) Close() {
	if d.stop != nil {
		d.stop()
	}
	if d.udp != nil {
		_ = d.udp.Close()
	}
	if d.tcp != nil {
		_ = d.tcp.Close()
	}
	d.wg.Wait()
	d.monitor.setState(protocol.DNSReleased)
	if d.allocation != nil {
		_ = d.allocation.Release()
	}
}
func (d *dnsForwarder) serveUDP(ctx context.Context) {
	defer d.monitor.setState(protocol.DNSUnknown)
	for {
		buf := make([]byte, 65535)
		n, peer, err := d.udp.ReadFromUDP(buf)
		if err != nil {
			return
		}
		q := newDNSQuery("udp")
		d.received()
		select {
		case d.slots <- struct{}{}:
		default:
			q.fail("admission", "concurrency_limit")
			d.monitor.record(q)
			continue
		}
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			defer func() { <-d.slots }()
			d.handle(ctx, q, buf[:n], func(response []byte) error {
				_, err := d.udp.WriteToUDP(response, peer)
				return err
			})
		}()
	}
}
func (d *dnsForwarder) serveTCP(ctx context.Context) {
	defer d.monitor.setState(protocol.DNSUnknown)
	for {
		conn, err := d.tcp.Accept()
		if err != nil {
			return
		}
		select {
		case d.slots <- struct{}{}:
		default:
			_ = conn.Close()
			q := newDNSQuery("tcp")
			q.fail("admission", "concurrency_limit")
			d.monitor.record(q)
			continue
		}
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			defer func() { <-d.slots }()
			defer conn.Close()
			// One query per connection; clients may reconnect. No idle connection can
			// retain an admission slot indefinitely.
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			q := newDNSQuery("tcp")
			var size [2]byte
			if _, err := io.ReadFull(conn, size[:]); err != nil {
				q.fail("query", "read_failed")
				d.monitor.record(q)
				return
			}
			payload := make([]byte, binary.BigEndian.Uint16(size[:]))
			if _, err := io.ReadFull(conn, payload); err != nil {
				q.fail("query", "read_failed")
				d.monitor.record(q)
				return
			}
			d.received()
			d.handle(ctx, q, payload, func(response []byte) error {
				binary.BigEndian.PutUint16(size[:], uint16(len(response)))
				_, err := conn.Write(append(size[:], response...))
				return err
			})
		}()
	}
}

func (d *dnsForwarder) received() {
	d.monitor.mu.Lock()
	d.monitor.status.Stats.Received++
	d.monitor.mu.Unlock()
}

func (d *dnsForwarder) handle(ctx context.Context, q *dnsQuery, payload []byte, write func([]byte) error) {
	upstream := func() ([]byte, error) { return d.exchangeUpstream(ctx, q, payload) }
	var response []byte
	var err error
	if d.policy != nil {
		response, err = d.policy.exchange(ctx, q, payload, upstream)
	} else {
		response, err = upstream()
	}
	// Only a validated single question can receive a local failure reply.
	// Keep the upstream, response or learn failure for the monitor.
	if err != nil && q.request != nil {
		response, err = q.errorResponse(dns.RcodeServerFailure)
	}
	if err != nil {
		d.monitor.record(q)
		return
	}
	// A slow log sink must not delay a negative answer to the resolver.
	err = write(response)
	if err == nil {
		d.monitor.mu.Lock()
		d.monitor.status.Stats.Replied++
		d.monitor.mu.Unlock()
	}
	d.monitor.record(q)
	if err != nil {
		q.fail("reply", "write_failed")
		d.monitor.record(q)
	}
}

func (d *dnsForwarder) exchangeUpstream(ctx context.Context, q *dnsQuery, payload []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, dnsTimeout)
	defer cancel()
	d.monitor.mu.Lock()
	d.monitor.status.Stats.Forwarded++
	d.monitor.mu.Unlock()
	var last error
	deadline, _ := ctx.Deadline()
	for _, address := range d.upstreams {
		// Keep attribution on the last resolver with time left to perform I/O.
		if ctx.Err() == nil && time.Now().Before(deadline) {
			q.Upstream = address
		}
		result, err := dnsExchange(ctx, q.Protocol, address, payload)
		if err == nil {
			return result, nil
		}
		last = err
	}
	var netErr net.Error
	if errors.Is(last, context.DeadlineExceeded) || (errors.As(last, &netErr) && netErr.Timeout()) {
		q.fail("upstream", "timeout")
	} else {
		q.fail("upstream", "transport_error")
	}
	return nil, last
}
func dnsExchange(ctx context.Context, protocol, address string, payload []byte) ([]byte, error) {
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, protocol, address)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	if protocol == "udp" {
		if _, err = conn.Write(payload); err != nil {
			return nil, err
		}
		response := make([]byte, 65535)
		n, err := conn.Read(response)
		return response[:n], err
	}
	var size [2]byte
	binary.BigEndian.PutUint16(size[:], uint16(len(payload)))
	if _, err = conn.Write(append(size[:], payload...)); err != nil {
		return nil, err
	}
	if _, err = io.ReadFull(conn, size[:]); err != nil {
		return nil, err
	}
	response := make([]byte, binary.BigEndian.Uint16(size[:]))
	_, err = io.ReadFull(conn, response)
	return response, err
}
