// Package uid manages egress leases for dedicated socket UIDs in a shared network namespace.
package uid

import (
	"context"

	"github.com/qiankunli/hostel/internal/host/network/egress"
)

// Lease owns enforcement independently of namespace allocation. A failed
// Acquire may return a lease whose cleanup must succeed before identity reuse.
type Lease interface {
	Update(context.Context, egress.PolicyMutation) (egress.Policy, error)
	Close(context.Context) error
}

type Provider interface {
	Acquire(context.Context, string, uint32) (Lease, error)
	Close(context.Context) error
}
