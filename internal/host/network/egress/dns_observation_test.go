package egress

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qiankunli/hostel/protocol"
	"golang.org/x/net/dns/dnsmessage"
)

// +case:id=dns_failure_source,desc=`Two REFUSED answers have different origins`,expect=`The policy and upstream counters remain distinct and snapshots never contain names`
func TestDNSFailureSource(t *testing.T) {
	query, answer := dnsTestMessages(t)
	for _, tc := range []struct {
		reason string
		code   dnsmessage.RCode
		deny   bool
		stats  protocol.DNSStats
	}{
		{"domain_denied", dnsmessage.RCodeRefused, true, protocol.DNSStats{PolicyDenied: 1}},
		{"refused", dnsmessage.RCodeRefused, false, protocol.DNSStats{UpstreamRefused: 1}},
		{"servfail", dnsmessage.RCodeServerFailure, false, protocol.DNSStats{UpstreamServFail: 1}},
		{"nxdomain", dnsmessage.RCodeNameError, false, protocol.DNSStats{UpstreamNXDomain: 1}},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			p := newPolicyForTest()
			if tc.deny {
				p.current.DefaultAction = "deny"
			}
			var a dnsmessage.Message
			if err := a.Unpack(answer); err != nil {
				t.Fatal(err)
			}
			a.RCode = tc.code
			a.Answers = nil
			data, err := a.Pack()
			if err != nil {
				t.Fatal(err)
			}
			q := newDNSQuery("udp")
			out, err := p.exchange(t.Context(), q, query, func() ([]byte, error) {
				if tc.deny {
					t.Fatal("query escaped policy")
				}
				return data, nil
			})
			if err != nil || a.Unpack(out) != nil || a.RCode != tc.code {
				t.Fatalf("response %v: %v", a, err)
			}
			var m DNSMonitor
			var failure DNSFailure
			m.SetFailureLogger(func(f DNSFailure, name string) {
				if name != "api.example.com." {
					t.Fatalf("logged name: %q", name)
				}
				failure = f
			})
			m.record(q)
			s := m.Snapshot()
			if s.Stats != tc.stats || failure.Reason != tc.reason || failure.QType != "A" || failure.RCode == "" {
				t.Fatalf("status %+v failure %+v", s, failure)
			}
			raw, err := json.Marshal(s)
			if err != nil || strings.Contains(string(raw), "example.com") {
				t.Fatalf("snapshot %s: %v", raw, err)
			}
			s.Stats = protocol.DNSStats{}
			if m.Snapshot().Stats != tc.stats {
				t.Fatal("snapshot aliases monitor")
			}
		})
	}
}

func TestDNSSamplingPerAllocation(t *testing.T) {
	var first, second DNSMonitor
	var logs atomic.Int32
	for _, m := range []*DNSMonitor{&first, &second} {
		m.SetFailureLogger(func(f DNSFailure, name string) {
			if m.Snapshot().Stats.PolicyDenied == 0 || name != "example.test." {
				t.Error("missing failure")
			}
			logs.Add(1)
		})
	}
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			q := newDNSQuery("udp")
			q.name = "example.test."
			q.fail("policy", "domain_denied")
			first.record(q)
			if i == 0 {
				second.record(q)
			}
		})
	}
	wg.Wait()
	if first.Snapshot().Stats.PolicyDenied != 100 || second.Snapshot().Stats.PolicyDenied != 1 || logs.Load() != 2 {
		t.Fatalf("first=%+v second=%+v logs=%d", first.Snapshot(), second.Snapshot(), logs.Load())
	}
}

func TestDNSForwarderFailureCounters(t *testing.T) {
	query, _ := dnsTestMessages(t)
	silent, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	d := NewDNSForwarder(DNSConfig{Listen: "127.0.0.1:0", Upstreams: []string{silent.LocalAddr().String(), "127.0.0.1:1"}}, newPolicyForTest())
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	var logged DNSFailure
	d.monitor.SetFailureLogger(func(f DNSFailure, _ string) { logged = f })
	var reply []byte
	d.handle(ctx, newDNSQuery("udp"), query, func(data []byte) error {
		reply = data
		return nil
	})
	checkDNSFailureReply(t, query, reply, dnsmessage.RCodeServerFailure)
	s := d.monitor.Snapshot()
	if s.Stats.UpstreamTimeout != 1 || s.Stats.UpstreamServFail != 0 || s.Stats.Replied != 1 ||
		s.Stats.Forwarded != 1 || logged.RCode != "SERVFAIL" || logged.Reason != "timeout" || logged.Upstream != silent.LocalAddr().String() {
		t.Fatalf("timeout %+v", s)
	}
	d.policy.current.DefaultAction = "deny"
	written := false
	d.monitor.SetFailureLogger(func(f DNSFailure, _ string) {
		logged = f
		if !written {
			t.Error("logged before writing response")
		}
	})
	d.handle(t.Context(), newDNSQuery("tcp"), query, func([]byte) error { written = true; return errors.New("closed") })
	s = d.monitor.Snapshot()
	if s.Stats.PolicyDenied != 1 || s.Stats.ReplyFailed != 1 || s.Stats.Replied != 1 || logged.Reason != "write_failed" {
		t.Fatalf("write %+v", s)
	}
}

func TestDNSInvalidQueryIsDropped(t *testing.T) {
	query, response := dnsTestMessages(t)
	d := NewDNSForwarder(DNSConfig{Listen: "127.0.0.1:0"}, newPolicyForTest())
	for _, payload := range [][]byte{nil, query[:len(query)-2], response} {
		d.handle(t.Context(), newDNSQuery("udp"), payload, func([]byte) error {
			t.Fatal("invalid query received a reply")
			return nil
		})
	}
	if stats := d.monitor.Snapshot().Stats; stats.InvalidQuery != 3 || stats.Forwarded != 0 {
		t.Fatalf("invalid requests: %+v", stats)
	}
}

func TestDNSOverload(t *testing.T) {
	d := NewDNSForwarder(DNSConfig{Listen: "127.0.0.1:0"}, nil)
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
