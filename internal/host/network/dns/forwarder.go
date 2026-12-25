// Package dns forwards Bed DNS queries to the carrier resolver over UDP and TCP.
package dns

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"

	wire "codeberg.org/miekg/dns"
	"github.com/qiankunli/hostel/internal/host/network/ports"
	"github.com/qiankunli/hostel/protocol"
)

const upstreamTimeout = 2 * time.Second

// Forwarder preserves the carrier's DNS (including Docker's loopback DNS)
// without exposing its network namespace to isolated processes. All requests are
// bounded by a common concurrency limit and timeout; this is not a DNS cache.
type Forwarder struct {
	monitor   Monitor
	config    Config
	listeners *ports.Pair
	policy    Policy
	slots     chan struct{}
	stop      context.CancelFunc
	wg        sync.WaitGroup
}

type Config struct {
	Listen    string
	Mode      string
	Upstreams []string
	Ports     *ports.Manager
	Owner     string
}

func NewForwarder(cfg Config, policy Policy) *Forwarder {
	d := &Forwarder{config: cfg, policy: policy, slots: make(chan struct{}, 64)}
	d.monitor.status.Mode = cfg.Mode
	return d
}

func (d *Forwarder) Monitor() *Monitor { return &d.monitor }

// Addr returns the bound resolver endpoint after Start succeeds.
func (d *Forwarder) Addr() netip.AddrPort {
	return d.listeners.UDP.LocalAddr().(*net.UDPAddr).AddrPort()
}

func (d *Forwarder) Start() error {
	pair, err := ports.ListenPair(d.config.Ports, d.config.Owner, d.config.Listen)
	if err != nil {
		return fmt.Errorf("network: DNS %w", err)
	}
	d.listeners = pair
	d.monitor.settings = Settings{Listen: d.Addr().String(), Upstreams: d.config.Upstreams, ConcurrencyLimit: cap(d.slots), TimeoutMS: upstreamTimeout.Milliseconds()}
	d.monitor.setState(protocol.DNSListening)
	ctx, cancel := context.WithCancel(context.Background())
	d.stop = cancel
	d.wg.Add(2)
	go func() { defer d.wg.Done(); d.serveUDP(ctx) }()
	go func() { defer d.wg.Done(); d.serveTCP(ctx) }()
	return nil
}

func (d *Forwarder) Close() {
	if d.stop != nil {
		d.stop()
	}
	if d.listeners != nil {
		_ = d.listeners.UDP.Close()
		_ = d.listeners.TCP.Close()
	}
	// Keep the reservation until all handlers using this address have drained.
	d.wg.Wait()
	d.monitor.setState(protocol.DNSReleased)
	if d.listeners != nil && d.listeners.Allocation != nil {
		_ = d.listeners.Allocation.Release()
	}
}

func (d *Forwarder) serveUDP(ctx context.Context) {
	defer d.monitor.setState(protocol.DNSUnknown)
	for {
		buf := make([]byte, 65535)
		n, peer, err := d.listeners.UDP.ReadFromUDP(buf)
		if err != nil {
			return
		}
		q := newQuery("udp")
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
				_, err := d.listeners.UDP.WriteToUDP(response, peer)
				return err
			})
		}()
	}
}

func (d *Forwarder) serveTCP(ctx context.Context) {
	defer d.monitor.setState(protocol.DNSUnknown)
	for {
		conn, err := d.listeners.TCP.Accept()
		if err != nil {
			return
		}
		select {
		case d.slots <- struct{}{}:
		default:
			_ = conn.Close()
			q := newQuery("tcp")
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
			q := newQuery("tcp")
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

func (d *Forwarder) received() {
	d.monitor.mu.Lock()
	d.monitor.status.Stats.Received++
	d.monitor.mu.Unlock()
}

func (d *Forwarder) handle(ctx context.Context, q *query, payload []byte, write func([]byte) error) {
	upstream := func() ([]byte, error) { return d.exchangeUpstream(ctx, q, payload) }
	response, err := d.exchange(ctx, q, payload, upstream)
	// Only a validated single question can receive a local failure reply.
	// Keep the upstream, response or learn failure for the monitor.
	if err != nil && q.request != nil {
		response, err = q.errorResponse(wire.RcodeServerFailure)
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

func (d *Forwarder) exchangeUpstream(ctx context.Context, q *query, payload []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, upstreamTimeout)
	defer cancel()
	d.monitor.mu.Lock()
	d.monitor.status.Stats.Forwarded++
	d.monitor.mu.Unlock()
	var last error
	deadline, _ := ctx.Deadline()
	for _, address := range d.config.Upstreams {
		// Keep attribution on the last resolver with time left to perform I/O.
		if ctx.Err() == nil && time.Now().Before(deadline) {
			q.Upstream = address
		}
		result, err := Exchange(ctx, q.Protocol, address, payload)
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

// Exchange sends one wire-format DNS message using the caller's deadline.
func Exchange(ctx context.Context, protocol, address string, payload []byte) ([]byte, error) {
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
