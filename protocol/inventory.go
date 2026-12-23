package protocol

import "time"

type InstanceState string

const (
	InstanceRetained   InstanceState = "retained"   // a resident bed is within its retention promise
	InstanceDraining   InstanceState = "draining"   // resident beds all expired, eviction in progress
	InstanceReleasable InstanceState = "releasable" // nothing resident; snapshots (if any) are remote
)

// InventoryStatus is the response to GET /v1/beds. All capacity and
// retention counters refer to the inventory captured in this response.
type InventoryStatus struct {
	Instance InventoryInstance `json:"instance"`
	Beds     []InventoryBed    `json:"beds"`
}

type InventoryInstance struct {
	Status           InstanceState  `json:"status"`
	Sync             string         `json:"sync"`
	Isolation        string         `json:"isolation"`
	OccupiedBeds     int            `json:"occupied_beds"`
	ResidentBeds     int            `json:"resident_beds"`
	MaxBeds          int            `json:"max_beds"`
	PinnedBeds       int            `json:"pinned_beds"`
	MaxPinnedBeds    int            `json:"max_pinned_beds"`
	PhaseCounts      map[string]int `json:"phase_counts"`
	ActivityCounts   map[string]int `json:"activity_counts"`
	RetainedUntil    *time.Time     `json:"retained_until"`
	LuggageBytes     int64          `json:"luggage_bytes"`
	LuggageHighBytes int64          `json:"luggage_high_bytes"`
	LuggageLowBytes  int64          `json:"luggage_low_bytes"`
}

// InventoryBed is one row of the scheduler-facing inventory: every bed this
// instance holds, in any lifecycle phase or as luggage. Generation is
// the last PERSISTED counter — an active bed's workspace may be ahead of it,
// which is exactly what "the authoritative copy is here" means.
type InventoryBed struct {
	Sync               SyncKind     `json:"sync"`
	ID                 ID           `json:"id"`
	Name               string       `json:"name"`
	Status             BedLifecycle `json:"status"`
	Generation         int64        `json:"generation"`
	SnapshotGeneration int64        `json:"snapshot_generation,omitempty"`
	SnapshotBytes      int64        `json:"snapshot_bytes,omitempty"`
	LocalBytes         int64        `json:"local_bytes,omitempty"`
	RestoreBytes       int64        `json:"restore_bytes,omitempty"`
	DataSynced         bool         `json:"data_synced"`
	Pinned             bool         `json:"pinned"`
	LastActiveAt       time.Time    `json:"last_active_at"`
	KeepaliveAt        time.Time    `json:"keepalive_at,omitzero"`
	RetainUntil        time.Time    `json:"retained_until,omitzero"` // resident beds only
	// Usage lets the scheduler weigh placement and migration: command
	// rate/duration derive from deltas between polls; Last{Persist,Restore}Ms
	// approximate this bed's migration cost (node-specific — see InventoryUsage).
	Usage InventoryUsage `json:"usage,omitzero"`
}

// InventoryUsage is the bed's activity picture for the upstream scheduler (placement,
// evict and migration decisions). Counters are cumulative over the bed's
// lifetime and travel with the snapshot; rates derive from deltas between
// inventory polls, so hostel keeps no windows. Like the rest of the
// inventory, every value is a stale-tolerant hint, never load-bearing.
type InventoryUsage struct {
	// Command volume: foreground, session and background runs alike.
	CmdCount   int64 `json:"cmd_count,omitempty"`
	CmdTotalMs int64 `json:"cmd_total_ms,omitempty"` // wall-clock sum
	// Node-specific: measured on the host that last ran the bed (its
	// store/network/disk speed). After a cross-host migration they describe
	// the previous host until re-measured here.
	LastPersistMs int64 `json:"last_persist_ms,omitempty"`
	LastRestoreMs int64 `json:"last_restore_ms,omitempty"`
}

// SyncKind identifies the synchronization backend for Bed data.
type SyncKind string
