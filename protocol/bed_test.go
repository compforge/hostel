package protocol_test

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/qiankunli/hostel/protocol"
)

// +case:id=public_bed_contract,desc=`A caller imports only protocol and reads a Bed detail with separate ID and Name`,expect=`Lifecycle, pillows, ports and diagnostic JSON survive without changing field paths or integer precision`
func TestBedDetailWireContract(t *testing.T) {
	wire, err := os.ReadFile("testdata/bed.json")
	if err != nil {
		t.Fatal(err)
	}
	var bed protocol.BedDetail
	if err := json.Unmarshal(wire, &bed); err != nil {
		t.Fatal(err)
	}
	if bed.ID != "bed-00000000000000000000000000000001" || bed.Name != "caller-bed" || bed.Status.Lifecycle.Phase != protocol.PhaseResident || !bed.Status.Lifecycle.Readiness.Ready {
		t.Fatalf("Bed identity/readiness: %+v", bed)
	}
	if bed.Generation != 9007199254740993 || bed.Status.Subsystems.Store.SnapshotGeneration != 9007199254740992 {
		t.Fatal("data generation lost integer precision")
	}
	if len(bed.Status.Pillows) != 1 || len(bed.Status.PortMappings) != 1 {
		t.Fatal("missing pillow or port mapping")
	}
	pillow, port := bed.Status.Pillows[0], bed.Status.PortMappings[0]
	if !pillow.Ready || len(pillow.Ports) != 1 || pillow.Ports[0] != port.Name || pillow.ExecutionID != port.ExecutionID || port.State != "listening" || port.BedPort != 8080 || port.HostPort != 24000 {
		t.Fatalf("pillow/port association: %+v %+v", pillow, port)
	}
	if bed.Activity.Operations[protocol.OpExec] != 1 || bed.Activity.Sessions[protocol.SessionKindCDP] != 1 {
		t.Fatal("activity kinds lost")
	}
	n := bed.Status.Subsystems.Network
	if n.Isolation.Level != "shared" || n.Isolation.Room != protocol.Dorm || n.Egress.Backend != "none" || n.Egress.State != protocol.EgressUnenforced || n.Egress.Effective != nil || n.Egress.Requested.DefaultAction != "allow" {
		t.Fatalf("network dimensions: %+v", n)
	}
	encoded, err := json.Marshal(bed)
	if err != nil {
		t.Fatal(err)
	}
	decode := func(raw []byte) any {
		t.Helper()
		var value any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if !reflect.DeepEqual(decode(wire), decode(encoded)) {
		t.Fatalf("wire contract changed: %s", encoded)
	}
}

func TestFilesystemRealizationWireContract(t *testing.T) {
	original := protocol.FilesystemStatus{Prepared: true, Realization: &protocol.FilesystemRealization{
		State: "prepared", PrivateData: "uid", CoreAccess: "unix_permissions", FileAPI: "bed_identity",
		Views:    []protocol.FilesystemViewStatus{{Pillow: "main", Mode: "proot", Rootfs: true, ReadWriteMounts: true}},
		Software: []protocol.SoftwareAccessStatus{{Path: "/usr/local", Prepared: true, Authorized: true}},
	}}
	raw, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var got protocol.FilesystemStatus
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, original) {
		t.Fatalf("realization lost: %s", raw)
	}
	var old protocol.FilesystemStatus
	if err := json.Unmarshal([]byte(`{"prepared":true}`), &old); err != nil || old.Realization != nil {
		t.Fatal("old response invented realized guarantees", err)
	}
}

// +case:id=bed_dns_wire,desc=`Polling Bed detail before and after DNS errors`,expect=`Traffic counters include zeroes, only nonzero errors appear and log context stays out of the response`
func TestBedDNSWireContract(t *testing.T) {
	dns := protocol.DNSStatus{Mode: "uid_redirect", State: protocol.DNSListening}
	for _, tc := range []struct {
		stats protocol.DNSStats
		want  string
	}{
		{protocol.DNSStats{}, `{"mode":"uid_redirect","state":"listening","stats":{"received":0,"forwarded":0,"replied":0}}`},
		{protocol.DNSStats{Received: 24, Forwarded: 24, Replied: 16, UpstreamTimeout: 8}, `{"mode":"uid_redirect","state":"listening","stats":{"received":24,"forwarded":24,"replied":16,"upstream_timeout":8}}`},
	} {
		dns.Stats = tc.stats
		raw, err := json.Marshal(dns)
		if err != nil {
			t.Fatal(err)
		}
		var got, want map[string]any
		if json.Unmarshal(raw, &got) != nil || json.Unmarshal([]byte(tc.want), &want) != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("DNS wire: %s, want %s", raw, tc.want)
		}
	}
}
