package handler

import (
	"github.com/qiankunli/hostel/internal/amenity"
	"github.com/qiankunli/hostel/protocol"

	apiview "github.com/qiankunli/hostel/internal/api/apiv1/view"
	"github.com/qiankunli/hostel/internal/bed"

	manager "github.com/qiankunli/hostel/internal/bed/manager"
	"github.com/qiankunli/hostel/internal/host/facts"
)

// statusObserver composes API views from domain-owned snapshots; it owns no
// lifecycle state and never probes the host during construction or reads.
type statusObserver struct {
	host      facts.SystemFacts
	beds      *manager.Manager
	amenities *amenity.Manager
}

// newStatusObserver uses the same boot snapshot supplied to the domain managers.
// Construction and status reads never probe the host.
func newStatusObserver(host facts.Snapshot, beds *manager.Manager, amenities *amenity.Manager) statusObserver {
	return statusObserver{beds: beds, amenities: amenities, host: host.System}
}

func (o statusObserver) Status() apiview.InstanceStatus {
	return apiview.InstanceStatus{
		SchemaVersion: apiview.StatusSchemaVersion,
		Capabilities: apiview.Capabilities{
			BedPillows: true, VolumePersistence: true, NetworkPolicy: true,
			TransferSyncs: []string{"copy", "restic"},
		},
		Host:   apiview.Host{Fact: o.host, Status: apiview.HostStatus{Ports: o.beds.PortStatus()}},
		Status: o.beds.Status(), Amenities: o.amenities.Status(),
	}
}

func (o statusObserver) BedStatus(b *bed.Bed, lifecycle manager.BedStatus) protocol.BedStatus {
	report := protocol.BedStatus{Lifecycle: lifecycle, Amenities: make(map[string]protocol.AmenityBinding)}
	if b == nil {
		return report
	}
	for name, binding := range o.amenities.BedStatus(b.ID) {
		report.Amenities[name] = protocol.AmenityBinding{TenantID: string(binding.TenantID), Status: binding.Status}
	}
	state := b.Status()
	report.Isolation = bed.SummarizeRoom(state.Filesystem.Room, state.Network.Isolation.Room)
	report.Subsystems.Filesystem = state.Filesystem.FilesystemStatus
	report.Subsystems.Privilege = state.Privilege
	report.Subsystems.Network = o.beds.BedNetworkStatus(b, state.Network)
	report.Subsystems.Store = state.Store
	report.Subsystems.Executor = state.Executor
	report.Subsystems.Resource = state.Resource
	report.Pillows = []protocol.PillowStatus{}
	for _, status := range o.beds.Pillows().Status(b) {
		report.Pillows = append(report.Pillows, apiview.PillowStatusFrom(status))
	}
	report.PortMappings = o.beds.PortMappings(b)
	return report
}
