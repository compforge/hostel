package network

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

func newPolicyForTest() *policyControl {
	return &policyControl{current: Policy{DefaultAction: "allow"}, apply: func(context.Context, Policy) error { return nil }, learn: func(context.Context, []dnsAddress) error { return nil }}
}
func TestPolicyMutationsAndFailedCommit(t *testing.T) {
	p := newPolicyForTest()
	ctx := context.Background()
	status, err := p.update(ctx, PolicyMutation{Replace: &Policy{DefaultAction: "deny", Egress: []Rule{{Action: "allow", Target: "EXAMPLE.COM."}}}})
	if err != nil || status.Egress[0].Target != "example.com" {
		t.Fatalf("replace = %+v %v", status, err)
	}
	status, err = p.update(ctx, PolicyMutation{Merge: []Rule{{Action: "deny", Target: "example.com"}, {Action: "allow", Target: "10.1.2.3/8"}}})
	if err != nil || len(status.Egress) != 2 || status.Egress[0].Action != "deny" || status.Egress[1].Target != "10.0.0.0/8" {
		t.Fatalf("merge = %+v %v", status, err)
	}
	status, err = p.update(ctx, PolicyMutation{Remove: []string{"EXAMPLE.COM."}})
	if err != nil || len(status.Egress) != 1 || status.DefaultAction != "deny" {
		t.Fatalf("delete = %+v %v", status, err)
	}
	p.apply = func(context.Context, Policy) error {
		return &PolicyUnchangedError{Err: errors.New("kernel denied update")}
	}
	_, err = p.update(ctx, PolicyMutation{Replace: &Policy{DefaultAction: "allow"}})
	if err == nil {
		t.Fatal("kernel error swallowed")
	}
	status, _ = p.update(ctx, PolicyMutation{})
	if status.DefaultAction != "deny" || len(status.Egress) != 1 {
		t.Fatal("failed kernel update changed reported policy")
	}
}
func TestPolicyRejectsInvalidTargetsAndActions(t *testing.T) {
	for _, target := range []string{"1.2.3.4; accept", "foo\nbar", "*", "a..b", "https://example.com", "10.0.0.0/999", "::1%lo"} {
		_, err := NormalizePolicy(Policy{Egress: []Rule{{Action: "allow", Target: target}}})
		if !errors.Is(err, ErrInvalidPolicy) {
			t.Errorf("target %q accepted", target)
		}
	}
	if _, err := NormalizePolicy(Policy{DefaultAction: "oops"}); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatal("invalid action accepted")
	}
	p, err := NormalizePolicy(Policy{Egress: []Rule{{Action: "allow", Target: "*.example.com"}, {Action: "deny", Target: "private.example.com"}, {Action: "deny", Target: "169.254.169.254"}}})
	if err != nil || p.domainAction("www.example.com.") != "allow" || p.domainAction("private.example.com") != "deny" || p.domainAction("example.com") != "deny" || !p.deniesIP(netip.MustParseAddr("169.254.169.254")) {
		t.Fatalf("policy matching: %+v %v", p, err)
	}
}
func dnsTestMessages(t *testing.T) ([]byte, []byte) {
	t.Helper()
	name, _ := dnsmessage.NewName("api.example.com.")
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
func TestDNSPolicyPublishesOnlyAfterKernelCommit(t *testing.T) {
	p := newPolicyForTest()
	_, err := p.update(t.Context(), PolicyMutation{Replace: &Policy{DefaultAction: "deny", Egress: []Rule{{Action: "allow", Target: "*.example.com"}}}})
	if err != nil {
		t.Fatal(err)
	}
	query, response := dnsTestMessages(t)
	learned := 0
	p.learn = func(_ context.Context, ips []dnsAddress) error {
		learned++
		if len(ips) != 1 || ips[0].IP.String() != "203.0.113.1" {
			t.Errorf("learned: %+v", ips)
		}
		return nil
	}
	if _, err := p.exchange(t.Context(), newDNSQuery("udp"), query, func() ([]byte, error) { return response, nil }); err != nil || learned != 1 {
		t.Fatalf("DNS learn: %v %d", err, learned)
	}
	p.learn = func(context.Context, []dnsAddress) error { return errors.New("nft failed") }
	q := newDNSQuery("udp")
	if out, err := p.exchange(t.Context(), q, query, func() ([]byte, error) { return response, nil }); err == nil || len(out) > 0 {
		t.Fatal("DNS response escaped failed kernel update")
	}
	if q.Stage != "learn" || q.Reason != "nft_update_failed" {
		t.Fatalf("learn failure: %+v", q)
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
			upstream := func() ([]byte, error) { return response, nil }
			policy := newPolicyForTest()
			got, err := policy.exchange(t.Context(), newDNSQuery("udp"), query, upstream)
			if err != nil || !bytes.Equal(got, response) {
				t.Fatalf("allowed reply changed: %x, %v", got, err)
			}
			policy.current.Egress = []Rule{{Action: "deny", Target: tc.deny}}
			got, err = policy.exchange(t.Context(), newDNSQuery("udp"), query, upstream)
			if err != nil {
				t.Fatal(err)
			}
			checkDNSFailureReply(t, query, got, dnsmessage.RCodeRefused)
		})
	}
}

func TestPolicyChangeDiscardsInFlightDNS(t *testing.T) {
	p := newPolicyForTest()
	query, response := dnsTestMessages(t)
	out, err := p.exchange(t.Context(), newDNSQuery("udp"), query, func() ([]byte, error) {
		_, err := p.update(t.Context(), PolicyMutation{Replace: &Policy{DefaultAction: "deny"}})
		return response, err
	})
	if err != nil {
		t.Fatal(err)
	}
	var got dnsmessage.Message
	if err := got.Unpack(out); err != nil || got.RCode != dnsmessage.RCodeRefused || len(got.Answers) > 0 {
		t.Fatalf("stale reply = %+v %v", got, err)
	}
}
func TestDisabledNetworkRejectsPolicies(t *testing.T) {
	var m *Pool
	if _, err := m.NetworkPolicy(t.Context(), "allocation", PolicyMutation{Replace: &Policy{DefaultAction: "deny"}}); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}

type policyEndpointForTest struct {
	fakeEndpoint
	control *policyControl
}

func (e *policyEndpointForTest) Policy() *policyControl { return e.control }

func TestNetworkPolicyRejectsRetiredAttachment(t *testing.T) {
	ctx := t.Context()
	ep := &policyEndpointForTest{control: newPolicyForTest()}
	m := testPool(nil)
	lease := &attachment{manager: m, key: "allocation", endpoint: ep, active: true}
	m.allocations[lease.key] = lease
	if _, err := m.NetworkPolicy(ctx, "allocation", PolicyMutation{}); err != nil {
		t.Fatal(err)
	}
	ep.err = errors.New("cleanup pending")
	if err := lease.Close(ctx); err == nil {
		t.Fatal("expected cleanup failure")
	}
	// Retained cleanup ownership must not make a retired namespace eligible
	// for policy reads or updates.
	for _, mutation := range []PolicyMutation{{}, {Replace: &Policy{DefaultAction: "deny"}}} {
		if _, err := m.NetworkPolicy(ctx, "allocation", mutation); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("retired policy operation: %v", err)
		}
	}
	if ep.control.current.DefaultAction != "allow" {
		t.Fatal("retired attachment policy changed")
	}
}

func TestUncertainCommitCannotBeReadAsEnforced(t *testing.T) {
	p := newPolicyForTest()
	p.apply = func(context.Context, Policy) error { return context.DeadlineExceeded }
	if _, err := p.update(t.Context(), PolicyMutation{Replace: &Policy{DefaultAction: "deny"}}); err == nil {
		t.Fatal("lost acknowledgement ignored")
	}
	if _, err := p.update(t.Context(), PolicyMutation{}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("uncertain policy reported: %v", err)
	}
	// DNS cannot authorize an old-policy grant while the kernel policy is unknown.
	query, response := dnsTestMessages(t)
	queried := false
	_, err := p.exchange(t.Context(), newDNSQuery("udp"), query, func() ([]byte, error) { queried = true; return response, nil })
	if err != nil || queried {
		t.Fatalf("unknown policy authorized DNS: %v queried=%t", err, queried)
	}
	p.apply = func(context.Context, Policy) error { return nil }
	status, err := p.update(t.Context(), PolicyMutation{Replace: &Policy{DefaultAction: "deny"}})
	if err != nil || status.DefaultAction != "deny" {
		t.Fatalf("repair: %+v %v", status, err)
	}
}
