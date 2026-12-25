// Package network coordinates network allocations, policy binding and recovery.
package network

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	hostel "github.com/qiankunli/hostel/internal"
	"github.com/qiankunli/hostel/internal/host/network/allocation"
	"github.com/qiankunli/hostel/internal/host/network/carrier"
	"github.com/qiankunli/hostel/internal/host/network/egress"
	"github.com/qiankunli/hostel/internal/host/network/netns"
	"github.com/qiankunli/hostel/internal/host/network/ports"
	hostprivilege "github.com/qiankunli/hostel/internal/host/privilege"
)

// Status is a cached startup verdict. Reading it never modifies networking.
type Status struct {
	Available bool              `json:"available"`
	Cause     hostel.ErrorCause `json:"cause,omitempty"`
	Backend   string            `json:"backend"`
	Reason    string            `json:"reason,omitempty"`
	Probe     carrier.Probe     `json:"probe"`
}

type acquisition struct {
	done  chan struct{}
	lease *attachment
	err   error
}

// Pool owns named network allocations. Keys are opaque caller-owned identities.
// allocationMu serializes address selection without blocking existing networks.
type Pool struct {
	publicGID    int
	mtu          int
	store        *allocation.Store
	ports        *ports.Manager
	needsProbe   bool
	startErr     error
	mu           sync.Mutex
	allocationMu sync.Mutex
	closeMu      sync.Mutex
	report       Status
	backend      netns.Backend
	allocations  map[string]*attachment
	pending      map[string]*acquisition
	closed       bool
}

// New constructs a pool. Start probes the backend with a disposable namespace;
// callers decide whether an unavailable backend permits their workload to run.
func New(publicGID int) *Pool {
	if publicGID == 0 {
		publicGID = hostprivilege.DefaultPublicGID
	}
	return &Pool{publicGID: publicGID, needsProbe: true, report: Status{Backend: "shared", Reason: "not started"}, allocations: make(map[string]*attachment), pending: make(map[string]*acquisition)}
}

// SetMTU supplies the startup observation before Start probes or creates networks.
func (m *Pool) SetMTU(mtu int) { m.mtu = mtu }

// SetPortManager is startup-only configuration supplied by the daemon.
func (m *Pool) SetPortManager(allocator *ports.Manager) { m.ports = allocator }

func (m *Pool) Status() Status {
	if m == nil {
		return Status{Backend: "shared", Reason: "network pool not configured"}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.report
}

func (m *Pool) Acquire(ctx context.Context, key string) (Attachment, error) {
	if m == nil || !m.Status().Available {
		return nil, egress.ErrUnavailable
	}
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, errors.New("network: manager closed")
		}
		if old := m.allocations[key]; old != nil {
			m.mu.Unlock()
			old.mu.Lock()
			active := old.active
			old.mu.Unlock()
			if active && old.current() {
				return old, nil
			}
			if err := old.Close(ctx); err != nil {
				return nil, err
			}
			continue
		}
		if pending := m.pending[key]; pending != nil {
			m.mu.Unlock()
			select {
			case <-pending.done:
				return pending.lease, pending.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		pending := &acquisition{done: make(chan struct{})}
		m.pending[key] = pending
		m.mu.Unlock()

		createCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		m.allocationMu.Lock()
		ep, err := m.backend.Create(createCtx, key)
		m.allocationMu.Unlock()
		cancel()
		if err != nil {
			err = fmt.Errorf("network: create allocation %s: %w", key, err)
		}

		m.mu.Lock()
		closed := m.closed
		if err == nil && !closed {
			pending.lease = &attachment{manager: m, key: key, endpoint: ep, active: true}
			m.allocations[key] = pending.lease
		} else if err == nil {
			pending.err = errors.New("network: manager closed")
		} else {
			pending.err = err
		}
		m.mu.Unlock()

		if closed && ep != nil {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
			pending.err = errors.Join(pending.err, ep.Close(cleanupCtx))
			cleanupCancel()
		}
		m.mu.Lock()
		if m.pending[key] == pending {
			delete(m.pending, key)
		}
		close(pending.done)
		m.mu.Unlock()
		if pending.err != nil {
			return nil, pending.err
		}
		log.Printf("network: attached key=%s", key)
		return pending.lease, nil
	}
}

func (m *Pool) Close(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.closeMu.Lock()
	defer m.closeMu.Unlock()
	m.mu.Lock()
	m.closed = true
	pending := make([]<-chan struct{}, 0, len(m.pending))
	for _, acquisition := range m.pending {
		pending = append(pending, acquisition.done)
	}
	m.mu.Unlock()
	for _, done := range pending {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.mu.Lock()
	allocations := make([]*attachment, 0, len(m.allocations))
	for _, lease := range m.allocations {
		allocations = append(allocations, lease)
	}
	m.mu.Unlock()
	var err error
	for _, lease := range allocations {
		if closeErr := lease.Close(ctx); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}
	if m.backend != nil {
		m.allocationMu.Lock()
		err = errors.Join(err, m.backend.Close(ctx))
		m.allocationMu.Unlock()
	}
	return err
}

func (m *Pool) SetAllocationStore(store *allocation.Store) { m.store = store }

func (m *Pool) Start(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("network: pool closed")
	}
	if !m.needsProbe {
		return m.startErr
	}
	if m.mtu == 0 {
		m.mtu = carrier.DetectMTU(ctx, carrier.FallbackMTU).Value
	}
	m.backend, m.report = m.probe(ctx)
	m.needsProbe = false
	if m.backend != nil && !m.report.Available {
		m.startErr = fmt.Errorf("network probe cleanup remains pending: %w", m.report.Probe.Err)
	}
	return m.startErr
}
