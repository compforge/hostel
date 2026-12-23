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

package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/qiankunli/hostel/internal/bed/resource"
	"github.com/qiankunli/hostel/protocol"
)

type rejectingResourceAdmission struct{}

func (rejectingResourceAdmission) Check() resource.AdmissionDecision {
	return resource.AdmissionDecision{Allowed: false, Reason: "carrier memory usage 95.0% reached 90% admission threshold"}
}

func (rejectingResourceAdmission) Report() resource.AdmissionReport {
	return resource.AdmissionReport{MemoryPressure: true, ResourceAdmission: protocol.ResourceAdmission{
		Enabled: true, Available: true, Accepting: false,
		MemoryPressureThresholdPercent: 80, MemoryThresholdPercent: 90, MemoryCurrentBytes: 950, MemoryLimitBytes: 1000,
		MemoryUsagePercent: 95, MemoryAvailable: true,
		Reason:    "carrier memory usage 95.0% reached 90% admission threshold",
		SampledAt: time.Unix(100, 0),
	}}
}

func TestResourcePressureBackpressureAndReporting(t *testing.T) {
	s := newTestServerWithBed(t)
	s.mgr.SetResourceAdmission(rejectingResourceAdmission{})

	rec := do(t, s, http.MethodPost, "/v1/beds", strings.NewReader(`{"id":"new-tenant","pillows":[{"name":"agent"}]}`), nil)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "RESOURCE_PRESSURE") {
		t.Fatalf("resource pressure = %d %s", rec.Code, rec.Body.String())
	}
	// Resource pressure rejects operations on a synced idle Bed.
	if rec = do(t, s, http.MethodGet, "/files/info?path=/workspace", nil, nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("idle Bed under pressure = %d %s", rec.Code, rec.Body.String())
	}

	rec = do(t, s, http.MethodGet, "/healthz", nil, nil)
	var health struct {
		ResourceAdmission struct {
			Enabled                        bool    `json:"enabled"`
			Available                      bool    `json:"available"`
			Accepting                      bool    `json:"accepting"`
			MemoryPressureThresholdPercent int     `json:"memory_pressure_threshold_percent"`
			MemoryUsagePercent             float64 `json:"memory_usage_percent"`
			MemoryLimitBytes               uint64  `json:"memory_limit_bytes"`
		} `json:"resource_admission"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode healthz: %v", err)
	}
	if !health.ResourceAdmission.Enabled || !health.ResourceAdmission.Available ||
		health.ResourceAdmission.Accepting || health.ResourceAdmission.MemoryUsagePercent != 95 ||
		health.ResourceAdmission.MemoryPressureThresholdPercent != 80 || health.ResourceAdmission.MemoryLimitBytes != 1000 {
		t.Fatalf("resource admission health = %+v", health.ResourceAdmission)
	}
}

func TestStatusReportsResourcePressure(t *testing.T) {
	s := newTestServerWithBed(t)
	s.mgr.SetResourceAdmission(rejectingResourceAdmission{})
	rec := do(t, s, http.MethodGet, "/v1/status", nil, nil)
	var status struct {
		Instance struct {
			Bed    *bool `json:"bed_pressure"`
			CPU    *bool `json:"cpu_pressure"`
			Memory *bool `json:"memory_pressure"`
		} `json:"instance"`
		Subsystems struct {
			Resource struct {
				Admission resource.AdmissionReport `json:"admission"`
			} `json:"resource"`
		} `json:"subsystems"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 200 || status.Instance.Bed == nil || *status.Instance.Bed || status.Instance.CPU == nil || *status.Instance.CPU || status.Instance.Memory == nil || !*status.Instance.Memory || status.Subsystems.Resource.Admission.Accepting {
		t.Fatalf("/v1/status: %s", rec.Body.String())
	}

	rec = do(t, s, http.MethodGet, "/v1/beds", nil, nil)
	var inventory struct {
		Instance map[string]any `json:"instance"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &inventory); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"bed_pressure", "bed_pressure_threshold_percent", "cpu_pressure", "memory_pressure", "resource_admission"} {
		if _, exists := inventory.Instance[field]; exists {
			t.Fatalf("/v1/beds instance contains Hostel resource field %q: %s", field, rec.Body.String())
		}
	}
}
