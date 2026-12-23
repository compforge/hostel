// Package netns creates and reclaims private network namespaces, links and routing.
package netns

import (
	"context"
	"os/exec"

	"github.com/qiankunli/hostel/internal/host/network/dns"
	"github.com/qiankunli/hostel/internal/host/network/egress"
)

// Endpoint owns one namespace until Close succeeds.
type Endpoint interface {
	Address() string
	Update(context.Context, egress.PolicyMutation) (egress.Policy, error)
	dns.Provider
	Wrap(*exec.Cmd)
	ResolverPath() string
	Gateway() string
	Close(context.Context) error
}

// Backend creates endpoints and retains any unfinished cleanup.
type Backend interface {
	Create(context.Context, string) (Endpoint, error)
	Close(context.Context) error
}
