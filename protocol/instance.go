package protocol

import "time"

// StatusSchemaVersion identifies the instance diagnostics wire contract.
// Increment for incompatible contracts. Additive fields keep the same version.
const StatusSchemaVersion = 15

// Capabilities describes API support. The corresponding subsystems report
// which mechanisms are configured and available on this instance.
type Capabilities struct {
	BedPillows        bool     `json:"bed_pillows"`
	VolumePersistence bool     `json:"volume_persistence"`
	NetworkPolicy     bool     `json:"network_policy"`
	TransferSyncs     []string `json:"transfer_syncs"`
}

// InstanceStatus is the response to GET /v1/status. Facilities own the
// contents of their individual amenity reports.
type InstanceStatus struct {
	Capabilities  Capabilities `json:"capabilities"`
	SchemaVersion int          `json:"schema_version"`
	Host          Host         `json:"host"`
	InstanceReport
	Amenities map[string]any `json:"amenities"`
}

// InstanceReport groups the Bed manager's pressure and subsystem snapshots.
// Instance and resource admission are always present in v15. Pointers let
// callers distinguish missing reports from valid zero-valued measurements.
type InstanceReport struct {
	Isolation     RoomStatus           `json:"isolation"`
	Instance      *InstancePressure    `json:"instance"`
	LocalCleanups []LocalCleanupReport `json:"local_cleanups"`
	Environment   EnvironmentReport    `json:"environment"`
	Subsystems    InstanceSubsystems   `json:"subsystems"`
}

type InstanceSubsystems struct {
	Configuration ConfigurationReport      `json:"configuration"`
	Filesystem    InstanceFilesystemStatus `json:"filesystem"`
	Privilege     InstancePrivilegeStatus  `json:"privilege"`
	Network       InstanceNetworkStatus    `json:"network"`
	Executor      InstanceExecutorStatus   `json:"executor"`
	Store         InstanceStoreStatus      `json:"store"`
	Resource      InstanceResourceStatus   `json:"resource"`
}

// InstancePressure reports pressure from live admission counters.
type InstancePressure struct {
	BedPressureThresholdPercent int  `json:"bed_pressure_threshold_percent"`
	BedPressure                 bool `json:"bed_pressure"`
	CPUPressure                 bool `json:"cpu_pressure"`
	MemoryPressure              bool `json:"memory_pressure"`
}

// EnvironmentReport records the real composition probe that exercises BedFS,
// networking, credentials and the Executor through normal Bed entry points.
// It is distinct from each subsystem's startup prerequisites.
type EnvironmentReport struct {
	ProbeStatus string    `json:"probe_status"`
	StartedAt   time.Time `json:"started_at,omitzero"`
	FinishedAt  time.Time `json:"finished_at,omitzero"`
	DurationMS  int64     `json:"duration_ms"`
	Error       string    `json:"error,omitempty"`
}

type LocalCleanupReport struct {
	BedID   string `json:"bed_id"`
	Running bool   `json:"running"`
	Error   string `json:"error,omitempty"`
}
