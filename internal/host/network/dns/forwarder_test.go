package dns

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/qiankunli/hostel/internal/host/network/ports"
	"github.com/qiankunli/hostel/protocol"
	"golang.org/x/net/dns/dnsmessage"
)

func TestDNSForwarderFailureCounters(t *testing.T) {
	query, _ := dnsTestMessages(t)
	silent, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	d := NewForwarder(Config{Mode: "gateway", Upstreams: []string{silent.LocalAddr().String(), "127.0.0.1:1"}}, testPolicy{})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	var logged Failure
	d.monitor.SetFailureLogger(func(f Failure, _ string) { logged = f })
	var reply []byte
	d.handle(ctx, newQuery("udp"), query, func(data []byte) error {
		reply = data
		return nil
	})
	var response dnsmessage.Message
	if err := response.Unpack(reply); err != nil || !response.Response || response.RCode != dnsmessage.RCodeServerFailure || response.ID != 42 ||
		len(response.Questions) != 1 || response.Questions[0].Name.String() != "api.example.com." ||
		len(response.Answers)+len(response.Authorities)+len(response.Additionals) != 0 {
		t.Fatalf("timeout reply: %v, %v", response, err)
	}
	s := d.monitor.Snapshot()
	if s.Stats.UpstreamTimeout != 1 || s.Stats.UpstreamServFail != 0 || s.Stats.Replied != 1 ||
		s.Stats.Forwarded != 1 || logged.RCode != "SERVFAIL" || logged.Reason != "timeout" || logged.Upstream != silent.LocalAddr().String() {
		t.Fatalf("timeout %+v", s)
	}
	d.policy = testPolicy{deny: true}
	written := false
	d.monitor.SetFailureLogger(func(f Failure, _ string) {
		logged = f
		if !written {
			t.Error("logged before writing response")
		}
	})
	d.handle(t.Context(), newQuery("tcp"), query, func([]byte) error { written = true; return errors.New("closed") })
	s = d.monitor.Snapshot()
	if s.Stats.PolicyDenied != 1 || s.Stats.ReplyFailed != 1 || s.Stats.Replied != 1 || logged.Reason != "write_failed" {
		t.Fatalf("write %+v", s)
	}
}

func TestDNSInvalidQueryIsDropped(t *testing.T) {
	query, response := dnsTestMessages(t)
	d := NewForwarder(Config{Listen: "127.0.0.1:0", Mode: "gateway"}, testPolicy{})
	for _, payload := range [][]byte{nil, query[:len(query)-2], response} {
		d.handle(t.Context(), newQuery("udp"), payload, func([]byte) error {
			t.Fatal("invalid query received a reply")
			return nil
		})
	}
	if stats := d.monitor.Snapshot().Stats; stats.InvalidQuery != 3 || stats.Forwarded != 0 {
		t.Fatalf("invalid requests: %+v", stats)
	}
}

func TestDNSOverload(t *testing.T) {
	d := NewForwarder(Config{Listen: "127.0.0.1:0", Mode: "gateway"}, testPolicy{})
	d.slots = make(chan struct{})
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, transport := range []string{"tcp", "udp"} {
		c, err := net.DialTimeout(transport, d.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if transport == "udp" {
			if _, err = c.Write([]byte{1}); err != nil {
				t.Fatal(err)
			}
		}
		c.Close()
	}
	deadline := time.Now().Add(2 * time.Second)
	for d.monitor.Snapshot().Stats.OverloadDropped < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if s := d.monitor.Snapshot(); s.Stats.OverloadDropped != 2 || s.Stats.Received != 1 || s.Stats.Forwarded != 0 {
		t.Fatalf("overload %+v", s)
	}
}

type blockingPolicy struct {
	testPolicy
	entered chan struct{}
	resume  chan struct{}
}

func (p blockingPolicy) CheckQuery(string) (uint64, string) {
	close(p.entered)
	<-p.resume
	return 0, "domain_denied"
}

func TestCloseKeepsReservationUntilHandlersDrain(t *testing.T) {
	allocator, err := ports.NewManager(24700, 24799)
	if err != nil {
		t.Fatal(err)
	}
	defer allocator.Close()
	policy := blockingPolicy{entered: make(chan struct{}), resume: make(chan struct{})}
	d := NewForwarder(Config{Listen: "127.0.0.1:0", Ports: allocator, Owner: "test/dns"}, policy)
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	defer close(policy.resume)
	query, _ := dnsTestMessages(t)
	conn, err := net.Dial("udp4", d.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write(query); err != nil {
		t.Fatal(err)
	}
	select {
	case <-policy.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not start")
	}
	done := make(chan struct{})
	go func() { d.Close(); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for d.Monitor().Snapshot().State == protocol.DNSListening && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if d.Monitor().Snapshot().State != protocol.DNSUnknown || len(allocator.Status()) != 1 {
		t.Fatal("expected a stopped listener with a reserved port")
	}
	policy.resume <- struct{}{}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("close did not finish")
	}
	if len(allocator.Status()) != 0 || d.Monitor().Snapshot().State != protocol.DNSReleased {
		t.Fatal("expected port release after drain")
	}
}
