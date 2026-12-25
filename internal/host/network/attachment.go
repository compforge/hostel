package network

import (
	"context"
	"fmt"
	"log"
	"os/exec"
	"sync"

	"github.com/qiankunli/hostel/internal/host/network/dns"
	"github.com/qiankunli/hostel/internal/host/network/netns"
)

// Attachment identifies one allocation, not a lookup by a reusable key.
// Enter wraps namespace entry; the caller owns final process credentials.
type Attachment interface {
	Enter(*exec.Cmd) error
	// ResolverPath is the allocation-owned resolver file for a prepared root view.
	ResolverPath() string
	Gateway() string
	Close(context.Context) error
}

type attachment struct {
	mu       sync.Mutex
	manager  *Pool
	key      string
	endpoint netns.Endpoint
	active   bool
}

func (a *attachment) current() bool {
	a.manager.mu.Lock()
	defer a.manager.mu.Unlock()
	return !a.manager.closed && a.manager.allocations[a.key] == a
}

func (a *attachment) Enter(cmd *exec.Cmd) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.active || !a.current() {
		return fmt.Errorf("network: allocation %s allocation is not active", a.key)
	}
	a.endpoint.Wrap(cmd)
	return nil
}

func (a *attachment) Gateway() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.active || !a.current() {
		return ""
	}
	return a.endpoint.Gateway()
}

func (a *attachment) ResolverPath() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.active || !a.current() {
		return ""
	}
	return a.endpoint.ResolverPath()
}

// Address is the namespace-side IP reachable from the carrier; it is not the
// gateway (the carrier-side endpoint of the veth).
func (a *attachment) Address() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.active || !a.current() {
		return ""
	}
	return a.endpoint.Address()
}

func (a *attachment) Close(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.manager.mu.Lock()
	current := a.manager.allocations[a.key] == a
	a.manager.mu.Unlock()
	if !current {
		a.active = false
		return nil
	}
	a.active = false
	if err := a.endpoint.Close(ctx); err != nil {
		return fmt.Errorf("network: release allocation %s: %w", a.key, err)
	}
	a.manager.mu.Lock()
	if a.manager.allocations[a.key] == a {
		delete(a.manager.allocations, a.key)
	}
	a.manager.mu.Unlock()
	log.Printf("network: detached key=%s", a.key)
	return nil
}

func (a *attachment) DNSMonitor() *dns.Monitor { return a.endpoint.DNSMonitor() }
