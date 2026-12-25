//go:build linux

package uid

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/qiankunli/go-stdx/randx"
	"github.com/qiankunli/hostel/internal/host/network/allocation"
	"github.com/qiankunli/hostel/internal/host/network/dns"
	"github.com/qiankunli/hostel/internal/host/network/egress"
	"github.com/qiankunli/hostel/internal/host/network/ports"
)

// backend installs only socket-owner-scoped rules in the current netns.
// Identity allocation and stopping its processes belong to the caller.
type backend struct {
	store     *allocation.Store
	mu        sync.Mutex
	nft       string
	ports     *ports.Manager
	upstreams []string
	leases    map[uint32]*lease
	closed    bool
}

func (b *backend) Acquire(ctx context.Context, key string, uid uint32) (Lease, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, egress.ErrUnavailable
	}
	if uid == 0 || uid == uint32(os.Geteuid()) {
		return nil, fmt.Errorf("UID policy requires a dedicated non-daemon identity")
	}
	if b.leases[uid] != nil {
		return nil, fmt.Errorf("UID %d still owns a network policy allocation", uid)
	}
	e := &lease{owner: b, uid: uid, name: "hu_" + randx.Hex(8)}
	var err error
	e.record, err = b.store.Add(allocation.Record{Kind: allocation.KindUID, Key: key, Name: e.name, UID: uid})
	if err != nil {
		return nil, err
	}
	initial := egress.Policy{DefaultAction: "allow"}
	e.policy = egress.NewController(initial, e.apply, e.learn)
	e.dns = dns.NewForwarder(dns.Config{
		Listen: "127.0.0.1:0", Mode: "uid_redirect", Upstreams: b.upstreams,
		Ports: b.ports, Owner: e.name + "/dns",
	}, e.policy)
	b.leases[uid] = e // Own partial allocation before any mutation.
	if err := e.dns.Start(); err != nil {
		return e, err
	}
	// Include the table in cleanup even if nft's reply is lost after commit.
	e.table = true
	if err := e.apply(ctx, initial); err != nil {
		return e, err
	}
	return e, nil
}
func (b *backend) Close(ctx context.Context) error {
	b.mu.Lock()
	b.closed = true
	leases := make([]*lease, 0, len(b.leases))
	for _, e := range b.leases {
		leases = append(leases, e)
	}
	b.mu.Unlock()
	var result error
	for _, e := range leases {
		result = errors.Join(result, e.Close(ctx))
	}
	return result
}
