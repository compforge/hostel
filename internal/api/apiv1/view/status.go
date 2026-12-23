package view

import (
	"github.com/qiankunli/hostel/internal/amenity"
	manager "github.com/qiankunli/hostel/internal/bed/manager"
	"github.com/qiankunli/hostel/internal/host/facts"
	hostnetwork "github.com/qiankunli/hostel/internal/host/network"
)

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

// InstanceStatus separates host observations from domain and facility status.
type InstanceStatus struct {
	Capabilities  Capabilities `json:"capabilities"`
	SchemaVersion int          `json:"schema_version"`
	Host          Host         `json:"host"`
	manager.Status
	Amenities map[string]amenity.Status `json:"amenities"`
}

// Host separates the immutable boot snapshot from live resource observations.
// Neither branch performs probes during a status read.
type Host struct {
	Fact   facts.SystemFacts `json:"fact"`
	Status HostStatus        `json:"status"`
}

type HostStatus struct {
	// Ports contains Hostel-managed allocations, not every OS listener.
	Ports []hostnetwork.PortStatus `json:"ports"`
}
