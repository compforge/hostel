package network

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/qiankunli/hostel/protocol"
)

func TestDNSForwarderPreservesTCPAndUDPWireMessages(t *testing.T) {
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	udpAddr, err := net.ResolveUDPAddr("udp4", tcp.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	udp, err := net.ListenUDP("udp4", udpAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	go func() {
		buf := make([]byte, 4096)
		n, peer, e := udp.ReadFromUDP(buf)
		if e == nil {
			_, _ = udp.WriteToUDP(buf[:n], peer)
		}
	}()
	go func() {
		c, e := tcp.Accept()
		if e != nil {
			return
		}
		defer c.Close()
		var size [2]byte
		if _, e = io.ReadFull(c, size[:]); e != nil {
			return
		}
		data := make([]byte, binary.BigEndian.Uint16(size[:]))
		if _, e = io.ReadFull(c, data); e == nil {
			_, _ = c.Write(append(size[:], data...))
		}
	}()
	d := newDNSForwarder("127.0.0.1", []string{tcp.Addr().String()})
	d.address = "127.0.0.1:0"
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		d.Close()
		if t.Failed() {
			return
		}
		s := d.monitor.Snapshot()
		if s.Stats.Received != 2 || s.Stats.Forwarded != 2 || s.Stats.Replied != 2 || s.State != protocol.DNSReleased {
			t.Fatalf("successful exchanges: %+v", s)
		}
		settings := d.monitor.Settings()
		settings.Upstreams[0] = "mutated"
		if d.monitor.Settings().Upstreams[0] != tcp.Addr().String() {
			t.Fatal("upstreams not detached")
		}
	}()
	if got := d.monitor.Snapshot().State; got != protocol.DNSListening {
		t.Fatalf("bound state: %q", got)
	}
	for _, tc := range []struct{ protocol, address string }{{"udp", d.udp.LocalAddr().String()}, {"tcp", d.tcp.Addr().String()}} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		payload := []byte{12, 34, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0}
		got, err := dnsExchange(ctx, tc.protocol, tc.address, payload)
		cancel()
		if err != nil || string(got) != string(payload) {
			t.Fatalf("%s got %v: %v", tc.protocol, got, err)
		}
	}
}

// +case:id=dns_port_pair,desc=`First TCP candidate is occupied on UDP`,expect=`Dynamic DNS moves both listeners; fixed and exhausted requests release TCP and return the bind error`
func TestDNSPortPairConflict(t *testing.T) {
	// Pick a candidate outside the ephemeral range and hold only its UDP socket.
	var blocker *net.UDPConn
	for port := 24020; port < 24120; port++ {
		addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
		probe, err := net.ListenTCP("tcp4", addr)
		if err != nil {
			continue
		}
		blocker, err = net.ListenUDP("udp4", &net.UDPAddr{IP: addr.IP, Port: port})
		probe.Close()
		if err == nil {
			break
		}
	}
	if blocker == nil {
		t.Fatal("no test port available for both TCP and UDP")
	}
	defer blocker.Close()
	first := blocker.LocalAddr().(*net.UDPAddr).Port
	for _, tc := range []struct {
		name    string
		address string
		last    int
		wantOK  bool
	}{
		{"fixed", blocker.LocalAddr().String(), first + 16, false},
		{"exhausted", "127.0.0.1:0", first, false},
		{"retry", "127.0.0.1:0", first + 16, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ports, err := NewPortManager(first, tc.last)
			if err != nil {
				t.Fatal(err)
			}
			defer ports.Close()
			d := newDNSForwarder("127.0.0.1", nil)
			d.address, d.owner, d.ports = tc.address, "test/dns", ports
			err = d.Start()
			if err == nil {
				defer d.Close()
			}
			if tc.wantOK {
				if err != nil {
					t.Fatal(err)
				}
				bound := d.udp.LocalAddr().(*net.UDPAddr).Port
				if bound <= first || bound > tc.last || d.address != d.tcp.Addr().String() ||
					d.address != d.udp.LocalAddr().String() || len(ports.Status()) != 1 {
					t.Fatalf("inconsistent DNS listeners: udp=%v tcp=%v allocations=%v", d.udp.LocalAddr(), d.tcp.Addr(), ports.Status())
				}
			} else if !errors.Is(err, syscall.EADDRINUSE) || len(ports.Status()) != 0 {
				t.Fatalf("expected UDP conflict without allocation: err=%v allocations=%v", err, ports.Status())
			}
			probe, err := net.Listen("tcp4", blocker.LocalAddr().String())
			if err != nil {
				t.Fatalf("first TCP candidate was not released: %v", err)
			}
			probe.Close()
		})
	}
}
