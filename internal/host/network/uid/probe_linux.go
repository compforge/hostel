//go:build linux

package uid

import (
	"context"
	"os"
	"os/exec"
	"time"

	"github.com/qiankunli/go-stdx/randx"
	hostel "github.com/qiankunli/hostel/internal"
	"github.com/qiankunli/hostel/internal/host/network/allocation"
	"github.com/qiankunli/hostel/internal/host/network/carrier"
	"github.com/qiankunli/hostel/internal/host/network/egress"
	"github.com/qiankunli/hostel/internal/host/network/ports"
)

// Probe validates the complete ruleset without changing routing or
// sysctls. Actual installation also verifies netlink mutation permissions.
func Probe(ctx context.Context, allocator *ports.Manager, store *allocation.Store) (Provider, carrier.Probe) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	probe := carrier.Probe{Stage: "tools", Cause: hostel.CauseCarrier}
	b := &backend{ports: allocator, store: store, leases: make(map[uint32]*lease)}
	var err error
	b.nft, err = exec.LookPath("nft")
	if err == nil {
		probe.Stage = "dns"
		b.upstreams, _, err = carrier.ReadResolvers()
	}
	if err == nil {
		probe.Stage = "capabilities"
		err = carrier.CheckCapabilities(false)
	}
	if err == nil {
		probe.Stage, probe.Attempted = "uid_rules", true
		name := "hu_probe_" + randx.Hex(6)
		rules := egress.RenderUIDPolicy(name, 4294967294, uint32(os.Geteuid()), "127.0.0.1", 53535, egress.Policy{DefaultAction: "deny"})
		_, err = carrier.Run(ctx, rules, b.nft, "--check", "-f", "-")
		if err == nil {
			// An empty, uniquely owned table exercises create/delete with no packet effect.
			_, err = carrier.Run(ctx, "create table inet "+name+"\ndelete table inet "+name+"\n", b.nft, "-f", "-")
		}
	}
	probe.DurationMS = time.Since(started).Milliseconds()
	if err != nil {
		probe.Err = hostel.WrapError(hostel.ErrUnavailable, "UID network policy probe", probe.Cause, err)
		probe.Error = probe.Err.Error()
		return nil, probe
	}
	probe.Stage, probe.Cause = "ready", ""
	return b, probe
}
