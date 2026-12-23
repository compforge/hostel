package egress

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/qiankunli/hostel/internal/host/network/ports"
	"github.com/qiankunli/hostel/protocol"
	"golang.org/x/net/dns/dnsmessage"
)

// +case:id=dns_soa_mailbox,desc=`AAAA has a CNAME and an SOA mailbox with a literal dot inside a label`,expect=`UDP and TCP preserve the negative answer byte for byte without authorizing new addresses`
func TestDNSForwarderPreservesTCPAndUDPWireMessages(t *testing.T) {
	name := dnsmessage.MustNewName("api.example.com.")
	msg := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: 42, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: name, Type: dnsmessage.TypeAAAA, Class: dnsmessage.ClassINET}},
	}
	query, err := msg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	msg.Response = true
	msg.Answers = []dnsmessage.Resource{{
		Header: dnsmessage.ResourceHeader{Name: name, Class: dnsmessage.ClassINET, TTL: 30},
		Body:   &dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName("cdn.example.com.")},
	}}
	msg.Authorities = []dnsmessage.Resource{{
		Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("example.com."), Class: dnsmessage.ClassINET, TTL: 60},
		Body:   &dnsmessage.SOAResource{NS: dnsmessage.MustNewName("ns.example.com."), MBox: dnsmessage.MustNewName("dns-team.example.com."), MinTTL: 60},
	}}
	wire, err := msg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	// Keep the label length and compression offsets intact.
	response := bytes.Replace(wire, []byte("dns-team"), []byte("dns.team"), 1)
	if bytes.Equal(wire, response) {
		t.Fatal("missing SOA mailbox label")
	}
	t.Run("nodata", func(t *testing.T) {
		testDNSForwarding(t, query, response, dnsmessage.RCodeSuccess)
	})
	t.Run("truncated authority", func(t *testing.T) {
		testDNSForwarding(t, query, response[:len(response)-1], dnsmessage.RCodeServerFailure)
	})
	t.Run("mismatched ID", func(t *testing.T) {
		query, response := dnsTestMessages(t)
		response[0] ^= 1
		testDNSForwarding(t, query, response, dnsmessage.RCodeServerFailure)
	})
}

func checkDNSFailureReply(t *testing.T, query, reply []byte, code dnsmessage.RCode) {
	t.Helper()
	var request, response dnsmessage.Message
	if err := request.Unpack(query); err != nil {
		t.Fatal(err)
	}
	if err := response.Unpack(reply); err != nil {
		t.Fatal(err)
	}
	if !response.Response || response.ID != request.ID || response.RCode != code ||
		len(response.Questions) != 1 || response.Questions[0] != request.Questions[0] ||
		len(response.Answers)+len(response.Authorities)+len(response.Additionals) != 0 {
		t.Fatalf("unexpected DNS failure reply: %+v", response)
	}
}

func testDNSForwarding(t *testing.T, query, response []byte, code dnsmessage.RCode) {
	t.Helper()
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
		_, peer, e := udp.ReadFromUDP(buf)
		if e == nil {
			_, _ = udp.WriteToUDP(response, peer)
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
			binary.BigEndian.PutUint16(size[:], uint16(len(response)))
			_, _ = c.Write(append(size[:], response...))
		}
	}()
	d := NewDNSForwarder(DNSConfig{Listen: "127.0.0.1:0", Upstreams: []string{tcp.Addr().String()}}, newPolicyForTest())
	d.policy.current = Policy{DefaultAction: "deny", Egress: []Rule{{Action: "allow", Target: "api.example.com"}}}
	d.policy.learn = func(context.Context, []DNSAddress) error {
		t.Error("unexpected DNS authorization")
		return nil
	}
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		d.Close()
		if t.Failed() {
			return
		}
		s := d.monitor.Snapshot()
		if code == dnsmessage.RCodeServerFailure && (s.Stats.InvalidResponse != 2 || s.Stats.UpstreamServFail != 0) {
			t.Fatalf("wrong failure attribution: %+v", s.Stats)
		}
		if s.Stats.Received != 2 || s.Stats.Forwarded != 2 || s.Stats.Replied != 2 || s.State != protocol.DNSReleased {
			t.Fatalf("successful exchanges: %+v", s)
		}
		settings := d.monitor.Settings()
		settings.Upstreams[0] = "mutated"
		if settings.Listen != d.Addr().String() || d.monitor.Settings().Upstreams[0] != tcp.Addr().String() {
			t.Fatal("unexpected DNS settings")
		}
	}()
	if got := d.monitor.Snapshot().State; got != protocol.DNSListening {
		t.Fatalf("bound state: %q", got)
	}
	for _, tc := range []struct{ protocol, address string }{{"udp", d.listeners.UDP.LocalAddr().String()}, {"tcp", d.listeners.TCP.Addr().String()}} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		got, err := ExchangeDNS(ctx, tc.protocol, tc.address, query)
		cancel()
		if err != nil {
			t.Fatalf("%s: %v", tc.protocol, err)
		}
		if code != dnsmessage.RCodeSuccess {
			checkDNSFailureReply(t, query, got, code)
		} else if !bytes.Equal(got, response) {
			t.Fatalf("%s changed upstream response: %v", tc.protocol, got)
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
			allocator, err := ports.NewManager(first, tc.last)
			if err != nil {
				t.Fatal(err)
			}
			defer allocator.Close()
			d := NewDNSForwarder(DNSConfig{Listen: tc.address, Owner: "test/dns", Ports: allocator}, nil)
			err = d.Start()
			if err == nil {
				defer d.Close()
			}
			if tc.wantOK {
				if err != nil {
					t.Fatal(err)
				}
				bound := d.listeners.UDP.LocalAddr().(*net.UDPAddr).Port
				if bound <= first || bound > tc.last || d.Addr().String() != d.listeners.TCP.Addr().String() ||
					d.Addr().String() != d.listeners.UDP.LocalAddr().String() || len(allocator.Status()) != 1 {
					t.Fatalf("inconsistent DNS listeners: udp=%v tcp=%v allocations=%v", d.listeners.UDP.LocalAddr(), d.listeners.TCP.Addr(), allocator.Status())
				}
			} else if !errors.Is(err, syscall.EADDRINUSE) || len(allocator.Status()) != 0 {
				t.Fatalf("expected UDP conflict without allocation: err=%v allocations=%v", err, allocator.Status())
			}
			probe, err := net.Listen("tcp4", blocker.LocalAddr().String())
			if err != nil {
				t.Fatalf("first TCP candidate was not released: %v", err)
			}
			probe.Close()
		})
	}
}
