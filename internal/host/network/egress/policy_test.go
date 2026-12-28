package egress

import (
	"context"
	"errors"
	"net/netip"
	"testing"
)

func newPolicyForTest() *Controller {
	return &Controller{current: Policy{DefaultAction: "allow"}, apply: func(context.Context, Policy) error { return nil }, learn: func(context.Context, []DNSAddress) error { return nil }}
}
func TestPolicyMutationsAndFailedCommit(t *testing.T) {
	p := newPolicyForTest()
	ctx := context.Background()
	status, err := p.Update(ctx, PolicyMutation{Replace: &Policy{DefaultAction: "deny", Egress: []Rule{{Action: "allow", Target: "EXAMPLE.COM."}}}})
	if err != nil || status.Egress[0].Target != "example.com" {
		t.Fatalf("replace = %+v %v", status, err)
	}
	status, err = p.Update(ctx, PolicyMutation{Merge: []Rule{{Action: "deny", Target: "example.com"}, {Action: "allow", Target: "10.1.2.3/8"}}})
	if err != nil || len(status.Egress) != 2 || status.Egress[0].Action != "deny" || status.Egress[1].Target != "10.0.0.0/8" {
		t.Fatalf("merge = %+v %v", status, err)
	}
	status, err = p.Update(ctx, PolicyMutation{Remove: []string{"EXAMPLE.COM."}})
	if err != nil || len(status.Egress) != 1 || status.DefaultAction != "deny" {
		t.Fatalf("delete = %+v %v", status, err)
	}
	p.apply = func(context.Context, Policy) error {
		return &PolicyUnchangedError{Err: errors.New("kernel denied update")}
	}
	_, err = p.Update(ctx, PolicyMutation{Replace: &Policy{DefaultAction: "allow"}})
	if err == nil {
		t.Fatal("kernel error swallowed")
	}
	status, _ = p.Update(ctx, PolicyMutation{})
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

func TestUncertainCommitCannotBeReadAsEnforced(t *testing.T) {
	p := newPolicyForTest()
	p.apply = func(context.Context, Policy) error { return context.DeadlineExceeded }
	if _, err := p.Update(t.Context(), PolicyMutation{Replace: &Policy{DefaultAction: "deny"}}); err == nil {
		t.Fatal("lost acknowledgement ignored")
	}
	if _, err := p.Update(t.Context(), PolicyMutation{}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("uncertain policy reported: %v", err)
	}
	// DNS cannot authorize an old-policy grant while the kernel policy is unknown.
	if _, reason := p.CheckQuery("api.example.com."); reason != "policy_unavailable" {
		t.Fatalf("unknown policy DNS decision: %q", reason)
	}
	p.apply = func(context.Context, Policy) error { return nil }
	status, err := p.Update(t.Context(), PolicyMutation{Replace: &Policy{DefaultAction: "deny"}})
	if err != nil || status.DefaultAction != "deny" {
		t.Fatalf("repair: %+v %v", status, err)
	}
}

func TestRequiresDNSPolicy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy Policy
		want   bool
	}{
		{"allow all", Policy{}, false},
		{"deny all", Policy{DefaultAction: "deny"}, false},
		{"IP deny", Policy{DefaultAction: "allow", Egress: []Rule{{"deny", "192.0.2.0/24"}}}, false},
		{"IP allow", Policy{Egress: []Rule{{"allow", "192.0.2.10"}}}, false},
		{"redundant allow", Policy{DefaultAction: "allow", Egress: []Rule{{"allow", "api.test"}}}, false},
		{"redundant deny", Policy{DefaultAction: "deny", Egress: []Rule{{"deny", "*.test"}}}, false},
		{"implicit deny", Policy{Egress: []Rule{{"allow", "api.test"}}}, true},
		{"wildcard deny", Policy{DefaultAction: "allow", Egress: []Rule{{"deny", "*.test"}}}, true},
		{"mixed", Policy{DefaultAction: "deny", Egress: []Rule{{"allow", "*.test"}, {"deny", "api.test"}, {"allow", "192.0.2.10"}}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NormalizePolicy(tc.policy)
			if err != nil {
				t.Fatal(err)
			}
			if got := p.RequiresDNSPolicy(); got != tc.want {
				t.Fatalf("RequiresDNSPolicy = %t, want %t", got, tc.want)
			}
		})
	}
}
