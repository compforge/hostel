package manager

import (
	"time"

	"github.com/qiankunli/hostel/protocol"
)

const (
	InstanceRetained   = protocol.InstanceRetained
	InstanceDraining   = protocol.InstanceDraining
	InstanceReleasable = protocol.InstanceReleasable
)

// statusOfInstance folds the inventory into the hostel-layer status. A zero
// RetainUntil (no idle TTL configured) counts as retained — releasable must
// never be concluded from unknown retention.
func statusOfInstance(beds []InventoryBed, now time.Time) protocol.InstanceState {
	hasResident, allExpired := false, true
	for _, b := range beds {
		switch b.Status.Phase {
		case PhaseInitializing:
			hasResident = true
			allExpired = false
			continue
		case PhasePurging:
			hasResident = true
			continue
		case PhaseFailed:
			continue
		case PhaseDormant:
			continue
		}
		hasResident = true
		if b.RetainUntil.IsZero() || b.RetainUntil.After(now) {
			allExpired = false
		}
	}
	switch {
	case hasResident && !allExpired:
		return InstanceRetained
	case hasResident:
		return InstanceDraining
	default:
		return InstanceReleasable
	}
}

func (m *Manager) InventoryStatus() protocol.InventoryStatus {
	beds := m.captureInventory()
	instance := protocol.InventoryInstance{
		Status:           statusOfInstance(beds, time.Now()),
		Sync:             m.SyncName(),
		Isolation:        string(m.RoomStatus().Effective),
		MaxBeds:          m.maxBeds,
		MaxPinnedBeds:    m.maxPinnedBeds,
		LuggageHighBytes: m.luggageHigh,
		LuggageLowBytes:  m.luggageLow,
		PhaseCounts:      map[string]int{},
		ActivityCounts:   map[string]int{string(ActivityIdle): 0, string(ActivityActive): 0},
	}
	for _, phase := range []Phase{PhaseResident, PhaseEvicting, PhasePurging, PhaseDormant, PhaseInitializing, PhaseFailed} {
		instance.PhaseCounts[string(phase)] = 0
	}
	var retainUntil time.Time
	retentionKnown := true
	for _, b := range beds {
		instance.PhaseCounts[string(b.Status.Phase)]++
		if b.Status.Activity != "" {
			instance.ActivityCounts[string(b.Status.Activity)]++
		}
		if b.Pinned {
			instance.PinnedBeds++
		}
		switch b.Status.Phase {
		case PhaseDormant:
			instance.LuggageBytes += b.LocalBytes
			continue
		case PhaseFailed:
			continue
		case PhaseResident, PhaseEvicting:
			instance.ResidentBeds++
		}
		instance.OccupiedBeds++
		if b.RetainUntil.IsZero() {
			retentionKnown = false
		} else if b.RetainUntil.After(retainUntil) {
			retainUntil = b.RetainUntil
		}
	}
	if instance.OccupiedBeds > 0 && retentionKnown {
		instance.RetainedUntil = &retainUntil
	}
	return protocol.InventoryStatus{Instance: instance, Beds: beds}
}
