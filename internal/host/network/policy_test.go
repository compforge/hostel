package network

import (
	"context"
	"errors"
	"testing"

	"github.com/qiankunli/hostel/internal/host/network/egress"
)

func TestDisabledNetworkRejectsPolicies(t *testing.T) {
	var m *Pool
	if _, err := m.NetworkPolicy(t.Context(), "allocation", egress.PolicyMutation{Replace: &egress.Policy{DefaultAction: "deny"}}); !errors.Is(err, egress.ErrUnavailable) {
		t.Fatal(err)
	}
}

type policyEndpointForTest struct {
	fakeEndpoint
	control *egress.Controller
}

func (e *policyEndpointForTest) Update(ctx context.Context, change egress.PolicyMutation) (egress.Policy, error) {
	return e.control.Update(ctx, change)
}

func TestNetworkPolicyRejectsRetiredAttachment(t *testing.T) {
	ctx := t.Context()
	control := egress.NewController(egress.Policy{DefaultAction: "allow"}, func(context.Context, egress.Policy) error {
		t.Fatal("retired attachment applied a policy")
		return nil
	}, nil)
	ep := &policyEndpointForTest{control: control}
	m := testPool(nil)
	lease := &attachment{manager: m, key: "allocation", endpoint: ep, active: true}
	m.allocations[lease.key] = lease
	if _, err := m.NetworkPolicy(ctx, "allocation", egress.PolicyMutation{}); err != nil {
		t.Fatal(err)
	}
	ep.err = errors.New("cleanup pending")
	if err := lease.Close(ctx); err == nil {
		t.Fatal("expected cleanup failure")
	}
	// Retained cleanup ownership must not make a retired namespace eligible
	// for policy reads or updates.
	for _, mutation := range []egress.PolicyMutation{{}, {Replace: &egress.Policy{DefaultAction: "deny"}}} {
		if _, err := m.NetworkPolicy(ctx, "allocation", mutation); !errors.Is(err, egress.ErrUnavailable) {
			t.Fatalf("retired policy operation: %v", err)
		}
	}
	if got, err := ep.control.Update(ctx, egress.PolicyMutation{}); err != nil || got.DefaultAction != "allow" {
		t.Fatal("retired attachment policy changed")
	}
}
