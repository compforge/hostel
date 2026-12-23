// Copyright 2026 Li Qiankun
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package manager

import (
	"time"

	model "github.com/qiankunli/hostel/internal/bed"
	"github.com/qiankunli/hostel/internal/bed/configuration"

	"github.com/qiankunli/hostel/internal/bed/executor"
	"github.com/qiankunli/hostel/internal/bed/filesystem"
	"github.com/qiankunli/hostel/internal/bed/network"
	"github.com/qiankunli/hostel/internal/bed/privilege"
	"github.com/qiankunli/hostel/internal/bed/resource"
	"github.com/qiankunli/hostel/internal/bed/store"
)

// Status aggregates instance signals and domain-owned Subsystem Status. Amenity
// facilities are peers and are composed separately by the Hostel instance.
type Status struct {
	Isolation     model.RoomStatus     `json:"isolation"`
	Instance      StatusInstance       `json:"instance"`
	LocalCleanups []LocalCleanupReport `json:"local_cleanups"`
	Environment   EnvironmentReport    `json:"environment"`
	Subsystems    struct {
		Configuration configuration.Report `json:"configuration"`
		Filesystem    filesystem.Status    `json:"filesystem"`
		Privilege     privilege.Status     `json:"privilege"`
		Network       network.Status       `json:"network"`
		Executor      executor.Status      `json:"executor"`
		Store         store.Status         `json:"store"`
		Resource      resource.Status      `json:"resource"`
	} `json:"subsystems"`
}

// StatusInstance reports pressure from live admission counters.
// +spec=`Only GET /v1/beds captures the inventory and its retention and capacity summary.`
// +link=component://docs/observability.md
type StatusInstance struct {
	Sync                        string `json:"sync"`
	BedPressureThresholdPercent int    `json:"bed_pressure_threshold_percent"`
	BedPressure                 bool   `json:"bed_pressure"`
	CPUPressure                 bool   `json:"cpu_pressure"`
	MemoryPressure              bool   `json:"memory_pressure"`
}

const (
	EnvironmentProbeNotRun  = "not_run"
	EnvironmentProbeRunning = "running"
	EnvironmentProbePassed  = "passed"
	EnvironmentProbeFailed  = "failed"
)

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

// Status returns subsystem snapshots only. Isolation and privilege facts
// were captured at startup; this method performs no host probes or remote I/O.
func (m *Manager) Status() Status {
	m.diagnosticsMu.RLock()
	environment := m.environment
	m.diagnosticsMu.RUnlock()
	resourceStatus := m.resourceManager.Status()
	report := Status{
		Instance: StatusInstance{
			Sync:                        m.SyncName(),
			BedPressureThresholdPercent: m.pressurePercent,
			BedPressure:                 m.BedPressure(),
			CPUPressure:                 resourceStatus.Admission.CPUPressure,
			MemoryPressure:              resourceStatus.Admission.MemoryPressure,
		},
		LocalCleanups: m.localCleanupReports(),
		Environment:   environment,
		Isolation:     m.RoomStatus(),
	}
	report.Subsystems.Filesystem = m.files.Status()
	report.Subsystems.Configuration = m.configurations.Status()
	report.Subsystems.Privilege = m.privileges.Status()
	report.Subsystems.Network = m.network.Status()
	report.Subsystems.Executor = m.executorManager.Status()
	report.Subsystems.Store = m.store.Status()
	report.Subsystems.Resource = resourceStatus
	return report
}

func (m *Manager) RoomStatus() model.RoomStatus {
	return model.SummarizeRoom(m.iso.Level().Room(), m.network.Status().Isolation.Room)
}

func (m *Manager) BedRoomStatus(b *model.Bed) model.RoomStatus {
	s := b.Status()
	return model.SummarizeRoom(s.Filesystem.Room, s.Network.Isolation.Room)
}

func (m *Manager) startEnvironmentProbe(started time.Time) {
	m.diagnosticsMu.Lock()
	m.environment = EnvironmentReport{ProbeStatus: EnvironmentProbeRunning, StartedAt: started}
	m.diagnosticsMu.Unlock()
}

func (m *Manager) finishEnvironmentProbe(started time.Time, err error) {
	finished := time.Now()
	report := EnvironmentReport{
		ProbeStatus: EnvironmentProbePassed,
		StartedAt:   started,
		FinishedAt:  finished,
		DurationMS:  finished.Sub(started).Milliseconds(),
	}
	if err != nil {
		report.ProbeStatus = EnvironmentProbeFailed
		report.Error = err.Error()
	}
	m.diagnosticsMu.Lock()
	m.environment = report
	m.diagnosticsMu.Unlock()
}

// BedModel returns an observation handle, never an admitted operation. It also
// covers initializing and retiring identities so detail queries keep one shape.
func (m *Manager) BedModel(name string) *model.Bed {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bedModelLocked(name)
}

func (m *Manager) bedModelLocked(name string) *model.Bed {
	if b := m.beds[name]; b != nil {
		return b.Bed
	}
	if b := m.retirements[name]; b != nil {
		return b.Bed
	}
	if init := m.initializations[name]; init != nil {
		return init.model
	}
	return nil
}

// BedObservation selects one lifecycle representation and its identity. Resident
// is set for a resident Bed; otherwise Initialization describes its transition.
// The handles are observations, not admitted operations or frozen subsystem state.
type BedObservation struct {
	Resident       *managedBed
	Model          *model.Bed
	Initialization InitializationStatus
}

// ObserveBed resolves existence across lifecycle collections in one critical
// section. A concurrent publication cannot fall between two absence checks.
// +rule=`A declared Bed must remain observable while it moves from initializing to resident.`
// +link:doc=docs/bed.md
func (m *Manager) ObserveBed(name string) (BedObservation, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b := m.beds[name]; b != nil {
		return BedObservation{Resident: b, Model: b.Bed}, true
	}
	initialization, ok := m.initializationLocked(name)
	if !ok {
		return BedObservation{}, false
	}
	return BedObservation{Model: m.bedModelLocked(name), Initialization: initialization}, true
}
