// Package network owns Bed network selection, bindings and policy publication.
package network

import (
	"context"
	"fmt"
	"log"
	"slices"
	"sync"
	"sync/atomic"

	hostel "github.com/qiankunli/hostel/internal"
	"github.com/qiankunli/hostel/internal/bed"
	"github.com/qiankunli/hostel/internal/bed/tool"
	hostnetwork "github.com/qiankunli/hostel/internal/host/network"
	"github.com/qiankunli/hostel/internal/host/network/allocation"
	"github.com/qiankunli/hostel/internal/host/network/carrier"
	"github.com/qiankunli/hostel/internal/host/network/egress"
	"github.com/qiankunli/hostel/internal/host/network/ports"
	"github.com/qiankunli/hostel/internal/host/network/uid"
	"github.com/qiankunli/hostel/protocol"
)

// Status retains the original probe error for startup checks.
type Status struct {
	protocol.InstanceNetworkStatus
	isolationErr error
}

func networkProbe(p carrier.Probe) protocol.NetworkProbe {
	return protocol.NetworkProbe{
		Attempted: p.Attempted, Stage: p.Stage, DurationMS: p.DurationMS,
		Error: p.Error, Cause: string(p.Cause),
	}
}

// These protocol types are shared with the network mechanism; Bed model
// conversion and enforcement scope remain owned here.
type Attachment = hostnetwork.Attachment
type Policy = egress.Policy
type Rule = egress.Rule
type PolicyMutation = egress.PolicyMutation

var ErrUnavailable = egress.ErrUnavailable
var ErrInvalidPolicy = egress.ErrInvalidPolicy

func NormalizePolicy(p Policy) (Policy, error) { return egress.NormalizePolicy(p) }

type Manager struct {
	mtuOnce          sync.Once
	mtu              atomic.Pointer[protocol.NetworkMTUStatus]
	stateDirectory   string
	allocationsStore *allocation.Store
	portMappings     *PortMappings
	config           Config
	ports            *ports.Manager
	dedicatedUIDs    bool
	uidPolicies      uid.Provider
	uidProbe         carrier.Probe
	bed.Noop
	provider    Provider
	pool        *hostnetwork.Pool
	status      bed.StatusWriter[bed.NetworkStatus]
	hookMu      sync.Mutex
	allocations map[*bed.Bed]*bedAllocation
}

func New(ctx context.Context) *Manager {
	return NewConfigured(ctx, Config{})
}

// SetPortManager supplies the daemon's allocator before network startup.
func (m *Manager) SetPortManager(allocator *ports.Manager) {
	m.ports = allocator
	if m.pool != nil {
		m.pool.SetPortManager(allocator)
	}
}

// SetDedicatedUIDs binds Privilege's actual startup choice, not its supported capabilities.
func (m *Manager) SetDedicatedUIDs(enabled bool) { m.dedicatedUIDs = enabled }

func NewConfigured(ctx context.Context, cfg Config) *Manager {
	if cfg.MTU == 0 {
		cfg.MTU = carrier.FallbackMTU
	}
	m := &Manager{config: cfg}
	if cfg.NetNS.Effective() != tool.Off {
		m.pool = hostnetwork.New(cfg.PublicGID)
	}
	return m
}
func (m *Manager) SetStateDirectory(path string) { m.stateDirectory = path }

func (m *Manager) Start(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if err := m.config.Validate(); err != nil {
		return fmt.Errorf("network: %w", err)
	}
	if m.stateDirectory != "" && m.allocationsStore == nil {
		var err error
		m.allocationsStore, err = hostnetwork.OpenAllocationStore(ctx, m.stateDirectory)
		if err != nil {
			return fmt.Errorf("network recovery: %w", err)
		}
		if m.pool != nil {
			m.pool.SetAllocationStore(m.allocationsStore)
		}
	}
	m.mtuOnce.Do(func() {
		report := carrier.DetectMTU(ctx, m.config.MTU)
		m.mtu.Store(&report)
		if m.pool != nil {
			m.pool.SetMTU(report.Value)
		}
	})
	if m.config.NetNS.Effective() == tool.Off {
		log.Printf("network: tool=netns policy=off reason=disabled_by_config")
	} else if starter, ok := m.provider.(interface{ Start(context.Context) error }); ok {
		if err := starter.Start(ctx); err != nil {
			return err
		}
	} else if m.pool != nil {
		if err := m.pool.Start(ctx); err != nil {
			return err
		}
	}
	if err := m.checkRequired(); err != nil {
		return err
	}
	if m.Status().Isolation.Level == string(Shared) && m.dedicatedUIDs && m.config.UIDNFT.Effective() != tool.Off && m.uidPolicies == nil {
		m.uidPolicies, m.uidProbe = uid.Probe(ctx, m.ports, m.allocationsStore)
		log.Printf("network: tool=uid_nft available=%t stage=%s cause=%s reason=%q", m.uidPolicies != nil, m.uidProbe.Stage, m.uidProbe.Cause, m.uidProbe.Error)
	}
	return tool.CheckRequired("network.uid_nft", m.Status().Tools["uid_nft"])
}
func (m *Manager) checkRequired() error {
	status := m.Status()
	if err := tool.CheckRequired("network.netns", status.Tools["netns"]); err != nil {
		return fmt.Errorf("%s: %w", err, status.isolationErr)
	}
	return nil
}
func (m *Manager) Status() Status {
	if m != nil && m.provider != nil {
		return m.describe(m.provider.Status())
	}
	var pool *hostnetwork.Pool
	if m != nil {
		pool = m.pool
	}
	return m.describe(pool.Status())
}

func (m *Manager) describe(report hostnetwork.Status) Status {
	netnsPolicy, uidPolicy := tool.Auto, tool.Auto
	uidAvailable, dedicated := false, false
	var uidProbe carrier.Probe
	if m != nil {
		netnsPolicy, uidPolicy = m.config.NetNS.Effective(), m.config.UIDNFT.Effective()
		uidAvailable, dedicated, uidProbe = m.uidPolicies != nil, m.dedicatedUIDs, m.uidProbe
	}
	selected := report.Available && netnsPolicy != tool.Off
	s := Status{InstanceNetworkStatus: protocol.InstanceNetworkStatus{
		Isolation: protocol.InstanceNetworkIsolation{
			NetworkIsolationStatus: protocol.NetworkIsolationStatus{Level: string(Shared), Room: bed.Dorm},
			Supported:              []string{string(Shared)},
			Probe:                  networkProbe(report.Probe),
		},
		Egress: protocol.EgressCapability{Backend: "none", Probe: networkProbe(uidProbe)},
	}}
	s.MTU.Source = "not_probed"
	if m != nil {
		if mtu := m.mtu.Load(); mtu != nil {
			s.MTU = *mtu
			s.MTU.Interfaces = slices.Clone(mtu.Interfaces)
		}
	}
	if selected {
		s.Isolation.Level, s.Isolation.Room = string(Private), bed.Suite
		s.Isolation.Supported = append(s.Isolation.Supported, string(Private))
		s.Egress.Backend, s.Egress.Probe = "netns_nft", networkProbe(report.Probe)
	} else {
		code, reason, probe := "netns_unavailable", report.Reason, report.Probe
		if netnsPolicy == tool.Off {
			code, reason = "disabled_by_config", "Network namespace is disabled by configuration"
			probe = carrier.Probe{Err: hostel.WrapError(hostel.ErrUnavailable, "network namespace disabled", hostel.CauseRequest, ErrUnavailable)}
		} else if probe.Stage == "forwarding" {
			code = "ipv4_forwarding_unavailable"
		}
		if probe.Err == nil {
			probe.Err = hostel.WrapError(hostel.ErrUnavailable, "network namespace", hostel.CauseUnknown, ErrUnavailable)
		}
		s.Isolation.Probe = networkProbe(probe)
		s.isolationErr = probe.Err
		s.Isolation.Diagnostic = &protocol.NetworkDiagnostic{Code: code, Cause: string(hostel.CauseOf(probe.Err)), Stage: probe.Stage, Message: reason}
	}
	netnsReason := ""
	if d := s.Isolation.Diagnostic; d != nil {
		netnsReason = d.Message
	}
	s.Tools = map[string]tool.Status{"netns": tool.Describe(netnsPolicy, tool.Requirements{Capabilities: []string{"CAP_NET_ADMIN", "CAP_SYS_ADMIN"}, Tools: []string{"ip", "nft"}, Conditions: []string{"Linux", "IPv4 forwarding", "DNS resolvers", "namespace entry and connectivity probe"}}, s.Isolation.Probe.Stage != "", report.Available, selected, netnsReason)}
	uidSelected := !selected && uidAvailable
	uidReason := "dedicated identity not selected"
	if dedicated {
		uidReason = uidProbe.Error
	}
	s.Tools["uid_nft"] = tool.Describe(uidPolicy, tool.Requirements{Capabilities: []string{"CAP_NET_ADMIN"}, Tools: []string{"nft"}, Conditions: []string{"Linux", "dedicated workload UID", "DNS resolvers", "socket UID filter and DNS NAT"}}, uidProbe.Stage != "", uidAvailable, uidSelected, uidReason)
	if uidSelected {
		s.Egress.Backend = "uid_nft"
	}
	if s.Egress.Backend == "none" {
		d := &protocol.NetworkDiagnostic{Code: "uid_nft_not_probed", Cause: string(hostel.CauseUnknown), Stage: "probe", Message: "UID egress has not been probed"}
		switch {
		case uidPolicy == tool.Off:
			d.Code, d.Cause, d.Stage, d.Message = "disabled_by_config", string(hostel.CauseRequest), "configuration", "UID egress is disabled by configuration"
		case !dedicated:
			d.Code, d.Stage, d.Message = "dedicated_identity_unavailable", "identity", "Dedicated workload identity is not selected"
		case uidProbe.Stage != "":
			d.Code, d.Cause, d.Stage, d.Message = "uid_nft_unavailable", string(uidProbe.Cause), uidProbe.Stage, uidProbe.Error
		}
		s.Egress.Diagnostic = d
	}
	return s
}
func (m *Manager) Acquire(ctx context.Context, id string) (Attachment, error) {
	if m.Status().Isolation.Level != string(Private) {
		return nil, nil
	}
	if m != nil && m.provider != nil {
		return m.provider.Acquire(ctx, id)
	}
	// Optional isolation is a Bed policy. The host pool itself returns an
	// unavailable error and never silently admits an unisolated allocation.
	return m.pool.Acquire(ctx, id)
}
func (m *Manager) NetworkPolicy(ctx context.Context, id string, change PolicyMutation) (Policy, error) {
	if m.Status().Isolation.Level != string(Private) {
		return Policy{}, m.UnavailableError()
	}
	if m != nil && m.provider != nil {
		return m.provider.NetworkPolicy(ctx, id, change)
	}
	if m == nil || m.pool == nil {
		return Policy{}, m.UnavailableError()
	}
	return m.pool.NetworkPolicy(ctx, id, change)
}

// UnavailableError carries the same attribution exposed in the capability report.
// Raw probe errors stay in operator status/logs, not client-facing messages.
func (m *Manager) UnavailableError() error {
	cause := hostel.CauseUnknown
	if d := m.Status().Egress.Diagnostic; d != nil {
		cause = hostel.ErrorCause(d.Cause)
	}
	return hostel.WrapError(hostel.ErrUnavailable, "bed network policy", cause, ErrUnavailable)
}

func (m *Manager) Close(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if m.uidPolicies != nil {
		if err := m.uidPolicies.Close(ctx); err != nil {
			return err
		}
	}
	var err error
	if m.provider != nil {
		err = m.provider.Close(ctx)
	} else {
		err = m.pool.Close(ctx)
	}
	if err != nil {
		return err
	}
	return m.allocationsStore.Close()
}
