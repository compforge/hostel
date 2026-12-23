package protocol

import "time"

type ConfigurationReport struct {
	Sources      []ConfigurationSourceStatus `json:"sources"`
	PreparedBeds int                         `json:"prepared_beds"`
}

// ConfigurationSourceStatus is host evidence, not a guarantee of process isolation or valid values.
type ConfigurationSourceStatus struct {
	Name              string    `json:"name"`
	DirectoryReadable bool      `json:"directory_readable"`
	Reason            string    `json:"reason"`
	ObservedAt        time.Time `json:"observed_at,omitzero"`
}

type InstanceFilesystemStatus struct {
	Room        RoomType               `json:"room"`
	Tools       map[string]ToolStatus  `json:"tools"`
	Requested   string                 `json:"requested"`
	Effective   string                 `json:"effective"`
	Ceiling     string                 `json:"ceiling"`
	Supported   []string               `json:"supported"`
	Mechanism   string                 `json:"mechanism"`
	ProcessView ProcessViewReport      `json:"process_view"`
	Probes      map[string]ProbeReport `json:"probes"`
}

// ProcessViewReport describes the selected process path view and mapping support.
// It is separate from the isolation level: a user-space view
// improves path compatibility but does not add a security boundary.
type ProcessViewReport struct {
	// Rootfs means native absolute data paths use the Bed root, with runtime overlays.
	Rootfs       bool           `json:"rootfs"`
	Mode         string         `json:"mode"`
	Available    bool           `json:"available"`
	Reason       string         `json:"reason,omitempty"`
	PathMappings MappingSupport `json:"path_mappings"`
}

// MappingSupport describes process-path behavior, independently of isolation Level.
// ReadOnly means the process mapping can enforce the declaration; API mutations
// enforce ReadOnly regardless of this support.
type MappingSupport struct {
	ReadWrite bool `json:"read_write"`
	ReadOnly  bool `json:"read_only"`
}

func (s MappingSupport) Supports(readOnly bool) bool {
	if readOnly {
		return s.ReadOnly
	}
	return s.ReadWrite
}

type PrivilegeLevel string

type PrivilegeSelection struct {
	Expected  PrivilegeLevel   `json:"expected"`
	Effective PrivilegeLevel   `json:"effective"`
	Supported []PrivilegeLevel `json:"supported"`
	Reason    string           `json:"reason,omitempty"`
	Probe     ProbeReport      `json:"probe"`
	Policy    BedUserReport    `json:"user"`
}

// UnixIdentity is the daemon's effective Unix identity at startup.
type UnixIdentity struct {
	UID int `json:"uid"`
	GID int `json:"gid"`
}

// BedUserReport describes how an instance assigns Unix users to Bed processes.
type BedUserReport struct {
	SupplementaryGIDs []int  `json:"supplementary_gids"`
	Strategy          string `json:"strategy"`
	UID               int    `json:"uid,omitempty"`
	GID               int    `json:"gid,omitempty"`
	UIDMin            int    `json:"uid_min,omitempty"`
	UIDMax            int    `json:"uid_max,omitempty"`
}

// CredentialHelperReport records whether the credential-switching helper was resolved.
// It is captured once during Manager construction; diagnostics reads do not
// repeat PATH discovery.
type CredentialHelperReport struct {
	Required  bool   `json:"required"`
	Available bool   `json:"available"`
	Path      string `json:"path,omitempty"`
	Error     string `json:"error,omitempty"`
}

// PrivilegeRequirements names the Linux capabilities needed to run and clean up Bed
// processes under an identity other than the daemon's own identity.
type PrivilegeRequirements struct {
	Capabilities        []string `json:"capabilities"`
	MissingCapabilities []string `json:"missing_capabilities,omitempty"`
	Satisfied           bool     `json:"satisfied"`
}

// InstancePrivilegeStatus is the cached, operator-facing privilege configuration and verdict.
type InstancePrivilegeStatus struct {
	Selection              PrivilegeSelection     `json:"selection"`
	ReservedUsers          int                    `json:"reserved_users"`
	PreconditionsSatisfied bool                   `json:"preconditions_satisfied"`
	Daemon                 UnixIdentity           `json:"daemon"`
	BedUser                BedUserReport          `json:"bed_user"`
	Helper                 CredentialHelperReport `json:"helper"`
	Requirements           PrivilegeRequirements  `json:"requirements"`
}

type InstanceExecutorStatus struct {
	SupervisorInlineLimitBytes *SupervisorInlineLimitStatus `json:"supervisor_inline_limit_bytes,omitempty"`
	Backend                    string                       `json:"backend"`
	Tools                      map[string]ToolStatus        `json:"tools"`
}

// InstanceStoreStatus is the safe operator view of persistence and explicit transfers. It
// intentionally omits remote coordinates and credentials.
type InstanceStoreStatus struct {
	DefaultSync         SyncKind `json:"default_sync"`
	Backend             string   `json:"backend"`
	TransfersConfigured bool     `json:"transfers_configured"`
	TransferInstanceID  string   `json:"transfer_instance_id"`
}

// ResourceAccounting describes whether exact per-bed accounting is active.
type ResourceAccounting struct {
	Tools     map[string]ToolStatus `json:"tools,omitempty"`
	Backend   string                `json:"backend"`
	Available bool                  `json:"available"`
	Reason    string                `json:"reason,omitempty"`
}

type InstanceResourceStatus struct {
	Accounting ResourceAccounting `json:"accounting"`
	Admission  *ResourceAdmission `json:"admission"`
}

type ResourceAdmission struct {
	Enabled                        bool      `json:"enabled"`
	Available                      bool      `json:"available"`
	Accepting                      bool      `json:"accepting"`
	Reason                         string    `json:"reason,omitempty"`
	CPUPressureThresholdPercent    int       `json:"cpu_pressure_threshold_percent"`
	MemoryPressureThresholdPercent int       `json:"memory_pressure_threshold_percent"`
	CPUThresholdPercent            int       `json:"cpu_threshold_percent"`
	MemoryThresholdPercent         int       `json:"memory_threshold_percent"`
	CPULimitCores                  float64   `json:"cpu_limit_cores"`
	CPUUsagePercent                float64   `json:"cpu_usage_percent"`
	CPUAvailable                   bool      `json:"cpu_available"`
	MemoryCurrentBytes             uint64    `json:"memory_current_bytes"`
	MemoryLimitBytes               uint64    `json:"memory_limit_bytes"`
	MemoryUsagePercent             float64   `json:"memory_usage_percent"`
	MemoryAvailable                bool      `json:"memory_available"`
	SampledAt                      time.Time `json:"sampled_at"`
}

// InstanceNetworkStatus reports independent isolation and egress mechanism choices for new Beds.
type InstanceNetworkStatus struct {
	MTU       NetworkMTUStatus         `json:"mtu"`
	Isolation InstanceNetworkIsolation `json:"isolation"`
	Egress    EgressCapability         `json:"egress"`
	Tools     map[string]ToolStatus    `json:"tools"`
}

type InstanceNetworkIsolation struct {
	NetworkIsolationStatus
	Supported []string     `json:"supported"`
	Probe     NetworkProbe `json:"probe"`
}

type EgressCapability struct {
	Backend    string             `json:"backend"`
	Diagnostic *NetworkDiagnostic `json:"diagnostic,omitempty"`
	Probe      NetworkProbe       `json:"probe"`
}

type NetworkProbe struct {
	Attempted  bool   `json:"attempted"`
	Stage      string `json:"stage"`
	DurationMS int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
	Cause      string `json:"cause,omitempty"`
}
