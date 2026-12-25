package egress

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/qiankunli/hostel/internal/host/network/dns"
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
	policy := newPolicyForTest()
	policy.current = Policy{DefaultAction: "deny", Egress: []Rule{{Action: "allow", Target: "api.example.com"}}}
	policy.learn = func(context.Context, []DNSAddress) error {
		t.Error("unexpected DNS authorization")
		return nil
	}
	t.Run("nodata", func(t *testing.T) {
		testDNSForwarding(t, policy, query, response, dnsmessage.RCodeSuccess)
	})
	t.Run("truncated authority", func(t *testing.T) {
		testDNSForwarding(t, policy, query, response[:len(response)-1], dnsmessage.RCodeServerFailure)
	})
	t.Run("mismatched ID", func(t *testing.T) {
		msg.Answers[0].Body = &dnsmessage.AAAAResource{AAAA: [16]byte{0x20, 0x01, 0x0d, 0xb8, 0, 1}}
		msg.ID++
		response, err := msg.Pack()
		if err != nil {
			t.Fatal(err)
		}
		testDNSForwarding(t, policy, query, response, dnsmessage.RCodeServerFailure)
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

func testDNSForwarding(t *testing.T, policy *Controller, query, response []byte, code dnsmessage.RCode) {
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
	d := dns.NewForwarder(dns.Config{Listen: "127.0.0.1:0", Mode: "uid_redirect", Upstreams: []string{tcp.Addr().String()}}, policy)
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		d.Close()
		if t.Failed() {
			return
		}
		s := d.Monitor().Snapshot()
		if code == dnsmessage.RCodeServerFailure && (s.Stats.InvalidResponse != 2 || s.Stats.UpstreamServFail != 0) {
			t.Fatalf("wrong failure attribution: %+v", s.Stats)
		}
		if s.Stats.Received != 2 || s.Stats.Forwarded != 2 || s.Stats.Replied != 2 || s.State != protocol.DNSReleased {
			t.Fatalf("successful exchanges: %+v", s)
		}
		settings := d.Monitor().Settings()
		settings.Upstreams[0] = "mutated"
		if settings.Listen != d.Addr().String() || d.Monitor().Settings().Upstreams[0] != tcp.Addr().String() {
			t.Fatal("unexpected listener or shared upstream list")
		}
	}()
	if got := d.Monitor().Snapshot().State; got != protocol.DNSListening {
		t.Fatalf("bound state: %q", got)
	}
	for _, transport := range []string{"udp", "tcp"} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		got, err := dns.Exchange(ctx, transport, d.Addr().String(), query)
		cancel()
		if err != nil {
			t.Fatalf("%s: %v", transport, err)
		}
		if code != dnsmessage.RCodeSuccess {
			checkDNSFailureReply(t, query, got, code)
		} else if !bytes.Equal(got, response) {
			t.Fatalf("%s changed upstream response: %v", transport, got)
		}
	}
}

func TestDNSPolicyPublishesOnlyAfterKernelCommit(t *testing.T) {
	p := newPolicyForTest()
	_, err := p.Update(t.Context(), PolicyMutation{Replace: &Policy{DefaultAction: "deny", Egress: []Rule{{Action: "allow", Target: "*.example.com"}}}})
	if err != nil {
		t.Fatal(err)
	}
	revision, reason := p.CheckQuery("api.example.com.")
	if reason != "" {
		t.Fatal(reason)
	}
	records := []dns.Record{{IP: netip.MustParseAddr("203.0.113.1"), TTL: 20}}
	learned := 0
	p.learn = func(_ context.Context, ips []DNSAddress) error {
		learned++
		if len(ips) != 1 || ips[0].IP.String() != "203.0.113.1" {
			t.Errorf("learned: %+v", ips)
		}
		return nil
	}
	if reason, err := p.CheckAnswer(t.Context(), revision, records); reason != "" || err != nil || learned != 1 {
		t.Fatalf("DNS learn: %q %v %d", reason, err, learned)
	}
	p.learn = func(context.Context, []DNSAddress) error { return errors.New("nft failed") }
	if reason, err := p.CheckAnswer(t.Context(), revision, records); err == nil || reason != "nft_update_failed" {
		t.Fatalf("learn failure: %q, %v", reason, err)
	}
}

func TestDNSPolicyAnswerRecords(t *testing.T) {
	for _, tc := range []struct {
		name  string
		qtype dnsmessage.Type
		body  dnsmessage.ResourceBody
		deny  string
	}{
		{"IPv4", dnsmessage.TypeA, &dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}}, "192.0.2.1"},
		{"IPv6", dnsmessage.TypeAAAA, &dnsmessage.AAAAResource{AAAA: netip.MustParseAddr("2001:db8::1").As16()}, "2001:db8::1"},
		{"alias", dnsmessage.TypeA, &dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName("cdn.example.com.")}, "cdn.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := dnsmessage.MustNewName("api.example.com.")
			msg := dnsmessage.Message{Questions: []dnsmessage.Question{{Name: name, Type: tc.qtype, Class: dnsmessage.ClassINET}}}
			query, err := msg.Pack()
			if err != nil {
				t.Fatal(err)
			}
			msg.Response = true
			msg.Answers = []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Name: name, Class: dnsmessage.ClassINET, TTL: 30},
				Body:   tc.body,
			}}
			response, err := msg.Pack()
			if err != nil {
				t.Fatal(err)
			}
			testDNSForwarding(t, newPolicyForTest(), query, response, dnsmessage.RCodeSuccess)
			policy := newPolicyForTest()
			policy.current.Egress = []Rule{{Action: "deny", Target: tc.deny}}
			testDNSForwarding(t, policy, query, response, dnsmessage.RCodeRefused)
		})
	}
}

func TestPolicyChangeDiscardsInFlightDNS(t *testing.T) {
	p := newPolicyForTest()
	revision, reason := p.CheckQuery("api.example.com.")
	if reason != "" {
		t.Fatal(reason)
	}
	_, err := p.Update(t.Context(), PolicyMutation{Replace: &Policy{DefaultAction: "deny"}})
	if err != nil {
		t.Fatal(err)
	}
	records := []dns.Record{{IP: netip.MustParseAddr("203.0.113.1"), TTL: 20}}
	if reason, err := p.CheckAnswer(t.Context(), revision, records); err != nil || reason != "policy_changed" || len(p.learned) != 0 {
		t.Fatalf("stale reply: %q %v, learned %v", reason, err, p.learned)
	}
}

func TestFenceRejectsInFlightDNSAndPolicyUpdates(t *testing.T) {
	p := NewController(Policy{DefaultAction: "deny", Egress: []Rule{{Action: "allow", Target: "*.example.com"}}},
		func(context.Context, Policy) error { t.Fatal("applied policy after fence"); return nil },
		func(context.Context, []DNSAddress) error { t.Fatal("learned address after fence"); return nil },
	)
	revision, reason := p.CheckQuery("api.example.com.")
	if reason != "" {
		t.Fatal(reason)
	}
	p.Fence()
	records := []dns.Record{{IP: netip.MustParseAddr("203.0.113.1"), TTL: 20}}
	if reason, err := p.CheckAnswer(t.Context(), revision, records); err != nil || reason != "policy_unavailable" {
		t.Fatalf("reply after fence: %q %v", reason, err)
	}
	if _, err := p.Update(t.Context(), PolicyMutation{Replace: &Policy{DefaultAction: "allow"}}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("update after fence: %v", err)
	}
}
