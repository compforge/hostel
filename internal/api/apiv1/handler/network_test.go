package handler

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/qiankunli/hostel/internal/bed/network"
)

func TestNetworkDiagnosticsWithoutManager(t *testing.T) {
	s := newTestServerWithBed(t)
	for _, path := range []string{"/healthz", "/v1/status"} {
		rec := do(t, s, http.MethodGet, path, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %s", path, rec.Body.String())
		}
		var body struct {
			Network network.Status `json:"network"`
		}
		payload := rec.Body.Bytes()
		if path == "/v1/status" {
			var envelope struct {
				Subsystems json.RawMessage `json:"subsystems"`
			}
			if err := json.Unmarshal(payload, &envelope); err != nil {
				t.Fatal(err)
			}
			payload = envelope.Subsystems
		}
		if err := json.Unmarshal(payload, &body); err != nil {
			t.Fatal(err)
		}
		if body.Network.Isolation.Level != "shared" || body.Network.Isolation.Diagnostic == nil {
			t.Fatalf("unavailable network not explained: %s", rec.Body.String())
		}
	}
}

func TestNetworkPolicyUnavailableDoesNotPretendSuccess(t *testing.T) {
	s := newTestServerWithBed(t)
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		rec := do(t, s, method, "/v1/beds/missing/network/policy", strings.NewReader(`{}`), nil)
		// Missing beds must not be allocated by policy requests.
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s missing bed: %d %s", method, rec.Code, rec.Body)
		}
	}
	if _, err := declareTestBed(s.mgr, t.Context(), "test-bed"); err != nil {
		t.Fatal(err)
	}
	rec := do(t, s, http.MethodPut, "/v1/beds/test-bed/network/policy", strings.NewReader(`{"defaultAction":"deny"}`), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"state":"unenforced"`) || !strings.Contains(rec.Body.String(), `"requested":{"defaultAction":"deny"`) {
		t.Fatalf("disabled policy: %d %s", rec.Code, rec.Body)
	}
}

// +case:id=network_status_views,desc=`Read each view for a Bed with an explicit policy`,expect=`Inventory remains compact and only the policy endpoint includes the rules`
func TestNetworkStatusViews(t *testing.T) {
	s := newTestServerWithBed(t)
	const bedPath = "/v1/beds/test-bed"
	const rules = `{"defaultAction":"deny","egress":[{"action":"allow","target":"example.org"}]}`
	if rec := do(t, s, http.MethodPut, bedPath+"/network/policy", strings.NewReader(rules), nil); rec.Code != http.StatusOK {
		t.Fatalf("set policy: %d %s", rec.Code, rec.Body)
	}
	object := func(path string, keys ...string) map[string]json.RawMessage {
		t.Helper()
		rec := do(t, s, http.MethodGet, path, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		raw := rec.Body.Bytes()
		var fields map[string]json.RawMessage
		for i := 0; ; i++ {
			fields = nil
			if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
				t.Fatalf("%s %v: expected object, got %s", path, keys[:i], raw)
			}
			if i == len(keys) {
				return fields
			}
			raw = fields[keys[i]]
		}
	}
	for _, path := range []string{"/v1/status", "/v1/beds"} {
		instance := object(path, "instance")
		if path == "/v1/beds" && len(instance["sync"]) == 0 {
			t.Fatalf("%s: missing sync", path)
		}
		for _, key := range []string{"volume_persistence", "network", "network_policy", "transfer_syncs", "file_transfers", "transfer_instance_id"} {
			if _, ok := instance[key]; ok {
				t.Errorf("%s duplicates capability %s", path, key)
			}
		}
		if path == "/v1/status" && (instance["sync"] != nil || instance["phase_counts"] != nil || instance["activity_counts"] != nil || instance["retained_until"] != nil) {
			t.Error("status includes inventory")
		}
	}
	n := object(bedPath, "status", "subsystems", "network")
	var summary map[string]json.RawMessage
	if err := json.Unmarshal(n["egress"], &summary); err != nil {
		t.Fatal(err)
	}
	if n["dns"] == nil || summary["state"] == nil || summary["requested"] != nil || summary["effective"] != nil {
		t.Fatalf("unexpected Bed network: %s", n)
	}
	health := object(bedPath + "/network/healthz")
	if !reflect.DeepEqual(health, summary) {
		t.Fatalf("health %s differs from Bed summary %s", health, summary)
	}
	policy := object(bedPath + "/network/policy")
	if !strings.Contains(string(policy["requested"]), "example.org") || string(policy["effective"]) != "null" {
		t.Fatalf("incomplete policy: %s", policy)
	}
}
