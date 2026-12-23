package network

import (
	"context"

	"github.com/qiankunli/hostel/internal/host/network/egress"
)

// NetworkPolicy only operates an already acquired namespace; it never
// allocates networking or silently accepts a policy on a shared network.
func (m *Pool) NetworkPolicy(ctx context.Context, key string, mutation egress.PolicyMutation) (egress.Policy, error) {
	if m == nil || !m.Status().Available {
		return egress.Policy{}, egress.ErrUnavailable
	}
	m.mu.Lock()
	lease := m.allocations[key]
	closed := m.closed
	m.mu.Unlock()
	if lease == nil || closed {
		return egress.Policy{}, egress.ErrUnavailable
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	if !lease.active || !lease.current() {
		return egress.Policy{}, egress.ErrUnavailable
	}
	provider, ok := lease.endpoint.(interface{ Policy() *egress.Controller })
	if !ok {
		return egress.Policy{}, egress.ErrUnavailable
	}
	return provider.Policy().Update(ctx, mutation)
}

func (a *attachment) DNSMonitor() *egress.DNSMonitor {
	if p, ok := a.endpoint.(egress.DNSProvider); ok {
		return p.DNSMonitor()
	}
	return nil
}
