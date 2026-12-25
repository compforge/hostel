//go:build linux

package uid

import (
	"context"
	"os"
	"sync"

	"github.com/qiankunli/hostel/internal/host/network/allocation"
	"github.com/qiankunli/hostel/internal/host/network/carrier"
	"github.com/qiankunli/hostel/internal/host/network/dns"
	"github.com/qiankunli/hostel/internal/host/network/egress"
)

type lease struct {
	closeMu  sync.Mutex
	owner    *backend
	uid      uint32
	name     string
	dns      *dns.Forwarder
	policy   *egress.Controller
	table    bool
	record   *allocation.Record
	released bool // protected by closeMu
}

func (e *lease) apply(ctx context.Context, p egress.Policy) error {
	dns := e.dns.Addr()
	_, err := carrier.Run(ctx, egress.RenderUIDPolicy(e.name, e.uid, uint32(os.Geteuid()), dns.Addr().String(), int(dns.Port()), p), e.owner.nft, "-f", "-")
	return egress.TransactionError(ctx, err)
}
func (e *lease) learn(ctx context.Context, addresses []egress.DNSAddress) error {
	_, err := carrier.Run(ctx, egress.RenderDNSSet(e.name, addresses), e.owner.nft, "-f", "-")
	return err
}
func (e *lease) Update(ctx context.Context, change egress.PolicyMutation) (egress.Policy, error) {
	return e.policy.Update(ctx, change)
}
func (e *lease) DNSMonitor() *dns.Monitor { return e.dns.Monitor() }

func (e *lease) Close(ctx context.Context) error {
	e.closeMu.Lock()
	defer e.closeMu.Unlock()
	if e.released {
		return nil
	}
	e.policy.Fence()
	if e.table {
		// add/delete is idempotent when creation or an earlier deletion timed out.
		if err := carrier.DeleteTables(ctx, e.owner.nft, e.name); err != nil {
			return err
		}
		e.table = false
	}
	e.dns.Close()
	if err := e.owner.store.Remove(e.record); err != nil {
		return err
	}
	e.released = true
	e.owner.mu.Lock()
	if e.owner.leases[e.uid] == e {
		delete(e.owner.leases, e.uid)
	}
	e.owner.mu.Unlock()
	return nil
}
