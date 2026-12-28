//go:build linux

package uid

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"sync"

	"github.com/qiankunli/hostel/internal/host/network/allocation"
	"github.com/qiankunli/hostel/internal/host/network/carrier"
	"github.com/qiankunli/hostel/internal/host/network/dns"
	"github.com/qiankunli/hostel/internal/host/network/egress"
)

type lease struct {
	mu       sync.Mutex // Serializes policy updates, listener ownership and release.
	owner    *backend
	uid      uint32
	name     string
	dns      *dns.Forwarder
	policy   *egress.Controller
	table    bool
	record   *allocation.Record
	released bool // protected by mu
}

func (e *lease) apply(ctx context.Context, p egress.Policy) error {
	rules, err := e.prepareDNS(p)
	if err != nil {
		return &egress.PolicyUnchangedError{Err: fmt.Errorf("prepare UID DNS: %w", err)}
	}
	_, err = carrier.Run(ctx, egress.RenderUIDPolicy(e.name, e.uid, uint32(os.Geteuid()), p, rules), e.owner.nft, "-f", "-")
	return egress.TransactionError(ctx, err)
}

func (e *lease) prepareDNS(p egress.Policy) (egress.UIDDNSRules, error) {
	redirect := p.RequiresDNSPolicy()
	rules := egress.UIDDNSRules{RemoveRedirect: e.dns != nil && !redirect}
	if !redirect && (p.DefaultAction == "allow" || !p.HasIPv4Allow()) {
		return rules, nil
	}
	if redirect && e.dns != nil {
		rules.Redirect = e.dns.Addr()
		return rules, nil
	}
	upstreams := e.owner.upstreams
	if upstreams == nil {
		var err error
		upstreams, _, err = carrier.ReadResolvers()
		if err != nil {
			if redirect {
				return rules, err
			}
			// Missing DNS must not prevent enforcement of an IP allowlist.
			log.Printf("network: uid=%d allocation=%s no DNS exception: %v", e.uid, e.name, err)
			return rules, nil
		}
	}
	if !redirect {
		for _, server := range upstreams {
			if addr, err := netip.ParseAddrPort(server); err == nil && addr.Addr().Is4() {
				rules.Resolvers = append(rules.Resolvers, addr.Addr())
			}
		}
		return rules, nil
	}
	forwarder := dns.NewForwarder(dns.Config{
		Listen: "127.0.0.1:0", Mode: "uid_redirect", Upstreams: upstreams,
		Ports: e.owner.ports, Owner: e.name + "/dns",
	}, e.policy)
	if err := forwarder.Start(); err != nil {
		return rules, err
	}
	e.dns = forwarder
	rules.Redirect = forwarder.Addr()
	return rules, nil
}

func (e *lease) learn(ctx context.Context, addresses []egress.DNSAddress) error {
	_, err := carrier.Run(ctx, egress.RenderDNSSet(e.name, addresses), e.owner.nft, "-f", "-")
	return err
}

func (e *lease) Update(ctx context.Context, change egress.PolicyMutation) (egress.Policy, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	hadListener := e.dns != nil
	result, err := e.policy.Update(ctx, change)
	// A lost acknowledgement may leave the redirect active. Only drain a
	// listener after confirmed removal or rejection of its initial install.
	var unchanged *egress.PolicyUnchangedError
	if err == nil && !result.RequiresDNSPolicy() || !hadListener && errors.As(err, &unchanged) {
		e.closeDNS()
	}
	return result, err
}

func (e *lease) DNSMonitor() *dns.Monitor {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.dns == nil {
		return nil
	}
	return e.dns.Monitor()
}

// Join handlers outside the controller lock so in-flight replies can drain.
func (e *lease) closeDNS() {
	if e.dns != nil {
		e.dns.Close()
		e.dns = nil
	}
}

func (e *lease) Close(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.released {
		return nil
	}
	e.policy.Fence()
	if e.table {
		// add/delete is idempotent when creation or an earlier deletion timed out.
		var err error
		if e.dns != nil {
			err = carrier.DeleteTables(ctx, e.owner.nft, e.name)
		} else {
			script := fmt.Sprintf("add table inet %s\ndelete table inet %s\n", e.name, e.name)
			_, err = carrier.Run(ctx, script, e.owner.nft, "-f", "-")
		}
		if err != nil {
			return err
		}
		e.table = false
	}
	e.closeDNS()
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
