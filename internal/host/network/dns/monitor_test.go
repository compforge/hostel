package dns

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/qiankunli/hostel/protocol"
	"golang.org/x/net/dns/dnsmessage"
)

type testPolicy struct{ deny bool }

func (p testPolicy) CheckQuery(string) (uint64, string) {
	if p.deny {
		return 0, "domain_denied"
	}
	return 0, ""
}

func (testPolicy) CheckAnswer(context.Context, uint64, []Record) (string, error) {
	return "", nil
}

func dnsTestMessages(t *testing.T) ([]byte, []byte) {
	t.Helper()
	name := dnsmessage.MustNewName("api.example.com.")
	query := dnsmessage.Message{Header: dnsmessage.Header{ID: 42}, Questions: []dnsmessage.Question{{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}}}
	raw, err := query.Pack()
	if err != nil {
		t.Fatal(err)
	}
	query.Response = true
	query.Answers = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 20}, Body: &dnsmessage.AResource{A: [4]byte{203, 0, 113, 1}}}}
	response, err := query.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return raw, response
}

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
			d := NewForwarder(Config{Listen: "127.0.0.1:0", Mode: "gateway"}, testPolicy{deny: tc.deny})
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
			q := newQuery("udp")
			out, err := d.exchange(t.Context(), q, query, func() ([]byte, error) {
				if tc.deny {
					t.Fatal("query escaped policy")
				}
				return data, nil
			})
			if err != nil || a.Unpack(out) != nil || a.RCode != tc.code {
				t.Fatalf("response %v: %v", a, err)
			}
			m := d.Monitor()
			var failure Failure
			m.SetFailureLogger(func(f Failure, name string) {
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
	var first, second Monitor
	var logs atomic.Int32
	for _, m := range []*Monitor{&first, &second} {
		m.SetFailureLogger(func(f Failure, name string) {
			if m.Snapshot().Stats.PolicyDenied == 0 || name != "example.test." {
				t.Error("missing failure")
			}
			logs.Add(1)
		})
	}
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			q := newQuery("udp")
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
