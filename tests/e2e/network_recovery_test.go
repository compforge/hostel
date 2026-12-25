//go:build e2e && linux

package e2e_test

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/qiankunli/hostel/internal/bed/network"
	"github.com/qiankunli/hostel/internal/bed/tool"
	"github.com/qiankunli/hostel/protocol"
)

// +case:id=private_netns_crash_recovery,desc=`Crash a daemon and resume a Bed on a fresh private netns`,expect=`Old egress rules do not block policy updates in the new namespace; record orphan network resources separately`
// +link:doc=docs/network.md
func TestPrivateNetworkCrashRecovery(t *testing.T) {
	if os.Getenv("HOSTEL_E2E_REQUIRE_NETWORK") != "1" {
		t.Skip("requires disposable privileged Linux network profile")
	}
	requireTestBinary(t)
	options := restrictedOptions()
	options.Bed.Network.NetNS = value(tool.Required)
	options.Bed.Filesystem.UID = value(tool.Required)
	listener := policyListener(t)
	root := newBedsRoot(t)
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	if err := os.Chmod(root, 0755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { assertNoNetworkRecords(t, root) })
	// This is a run-owned carrier. Evidence collection never removes namespaces
	// from an arbitrary host; the disposable carrier owns final reclamation.
	t.Cleanup(func() {
		for _, args := range [][]string{{"ip", "netns", "list"}, {"nft", "list", "tables"}} {
			out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != "" {
				t.Errorf("network resources leaked: command=%v err=%v output=%s", args, err, out)
			}
			t.Logf("residual resources after both daemon fixtures close: %v err=%v\n%s", args, err, out)
		}
	})
	const name = "private-recovery"
	declaration := map[string]any{"id": name, "networkPolicy": map[string]any{"defaultAction": "deny"}, "pillows": workspacePillows()}
	const sentinel = "hostel_recovery_foreign"
	if out, err := exec.Command("nft", "add", "table", "inet", sentinel).CombinedOutput(); err != nil {
		t.Fatalf("foreign table fixture: %v %s", err, out)
	}
	t.Cleanup(func() {
		out, err := exec.Command("nft", "-j", "list", "table", "inet", sentinel).CombinedOutput()
		var tables any
		if err != nil || json.Unmarshal(out, &tables) != nil {
			t.Errorf("recovery removed unrelated table: %v %s", err, out)
		}
		if out, err := exec.Command("nft", "delete", "table", "inet", sentinel).CombinedOutput(); err != nil {
			t.Errorf("foreign table fixture cleanup: %v %s", err, out)
		}
	})
	var before protocol.BedDetail
	var oldNamespace string
	observe := func(t *testing.T, c *apiClient) (protocol.BedDetail, string, string) {
		t.Helper()
		var detail protocol.BedDetail
		response, err := c.json(t.Context(), "GET", "/v1/beds/"+name, "", nil, &detail)
		if err != nil {
			t.Fatal(err)
		}
		must2xx(t, "private network detail", response)
		n := detail.Status.Subsystems.Network
		if n.Isolation.Level != "private" || n.Isolation.Gateway == "" {
			t.Fatalf("private network unavailable: %+v", n)
		}
		result, response := c.command(t, name, map[string]any{"command": "readlink /proc/self/ns/net", "timeout": 5000})
		must2xx(t, "observe Bed netns", response)
		assertCommandExit(t, result, 0)
		namespace := strings.TrimSpace(result.Stdout)
		// Linux can reuse a namespace inode after teardown. Match the live
		// Bed to its named mount while both are present, then compare names.
		mounts, err := os.ReadDir("/run/netns")
		if err != nil {
			t.Fatal(err)
		}
		var mounted string
		for _, mount := range mounts {
			info, err := mount.Info()
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprintf("net:[%d]", info.Sys().(*syscall.Stat_t).Ino) == namespace {
				mounted = mount.Name()
				break
			}
		}
		if mounted == "" {
			t.Fatalf("no named network namespace for Bed %s (%q)", detail.ID, namespace)
		}
		t.Logf("Bed %s uses %s at /run/netns/%s", detail.ID, namespace, mounted)
		return detail, mounted, net.JoinHostPort(n.Isolation.Gateway, fmt.Sprint(listener.Addr().(*net.TCPAddr).Port))
	}
	if !t.Run("before-crash", func(t *testing.T) {
		target := startTarget(t, targetOptions{executor: "supervisor", config: &options, bedsRoot: root})
		c := target.client
		policyRequest(t, c, "POST", "/v1/beds", declaration, http.StatusAccepted)
		c.waitBed(t, name, func(b bedView) bool { return b.Status.Readiness.Ready }, "private Bed ready")
		var address string
		before, oldNamespace, address = observe(t, c)
		policyRequest(t, c, "PUT", "/v1/beds/"+name+"/network/policy", map[string]any{"defaultAction": "allow"}, http.StatusOK)
		assertPolicyConnection(t, c, name, "", address, true)
		policyRequest(t, c, "PUT", "/v1/beds/"+name+"/network/policy", map[string]any{"defaultAction": "deny"}, http.StatusOK)
		assertPolicyConnection(t, c, name, "", address, false)
		target.crash()
	}) {
		return
	}
	t.Run("after-crash", func(t *testing.T) {
		c := startTarget(t, targetOptions{executor: "supervisor", config: &options, bedsRoot: root}).client
		policyRequest(t, c, "POST", "/v1/beds", declaration, http.StatusAccepted)
		c.waitBed(t, name, func(b bedView) bool { return b.Status.Readiness.Ready }, "private Bed resumed")
		after, namespace, address := observe(t, c)
		if _, err := os.Stat(filepath.Join("/run/netns", oldNamespace)); !os.IsNotExist(err) {
			t.Fatalf("old namespace %s was not reclaimed: %v", oldNamespace, err)
		}
		if after.ID != before.ID || after.Status.Subsystems.Privilege.UID != before.Status.Subsystems.Privilege.UID || namespace == oldNamespace {
			t.Fatalf("invalid recovery: old ID=%s UID=%d netns=%s; new ID=%s UID=%d netns=%s", before.ID, before.Status.Subsystems.Privilege.UID, oldNamespace, after.ID, after.Status.Subsystems.Privilege.UID, namespace)
		}
		assertPolicyConnection(t, c, name, "", address, false)
		policyRequest(t, c, "PUT", "/v1/beds/"+name+"/network/policy", map[string]any{"defaultAction": "allow"}, http.StatusOK)
		assertPolicyConnection(t, c, name, "", address, true)
		t.Logf("retained Bed %s UID %d changed namespace %s -> %s and gateway %s -> %s; policy update passed", after.ID, after.Status.Subsystems.Privilege.UID, oldNamespace, namespace, before.Status.Subsystems.Network.Isolation.Gateway, after.Status.Subsystems.Network.Isolation.Gateway)
	})
}

// +case:id=network_probe_without_admin,desc=`Start a restricted carrier twice with the same beds-root`,expect=`Each daemon serves commands on shared networking without leaving a probe allocation`
func TestNetworkProbeWithoutAdmin(t *testing.T) {
	if os.Getenv("HOSTEL_E2E_REQUIRE_NO_NETWORK_ADMIN") != "1" {
		t.Skip("requires a Linux carrier without NET_ADMIN and SYS_ADMIN")
	}
	requireTestBinary(t)
	root := newBedsRoot(t)
	for _, boot := range []string{"first", "restart"} {
		if !t.Run(boot, func(t *testing.T) {
			c := startTarget(t, targetOptions{bedsRoot: root}).client
			var status struct {
				Subsystems struct{ Network network.Status }
			}
			response, err := c.json(t.Context(), "GET", "/v1/status", "", nil, &status)
			if err != nil {
				t.Fatal(err)
			}
			must2xx(t, "network status", response)
			n := status.Subsystems.Network
			if n.Isolation.Level != "shared" || n.Egress.Backend != "none" ||
				n.Isolation.Probe.Stage != "capabilities" || n.Isolation.Probe.Attempted ||
				!strings.Contains(n.Isolation.Probe.Error, "CAP_NET_ADMIN") || !strings.Contains(n.Isolation.Probe.Error, "CAP_SYS_ADMIN") ||
				n.Egress.Probe.Stage != "capabilities" || n.Egress.Probe.Attempted || !strings.Contains(n.Egress.Probe.Error, "CAP_NET_ADMIN") {
				t.Fatalf("unexpected restricted carrier status: %+v", n)
			}
			must2xx(t, "create Bed", c.createBed(t, boot))
			result, response := c.command(t, boot, map[string]any{"command": "printf online", "timeout": 5000})
			must2xx(t, "run command", response)
			assertCommandExit(t, result, 0)
			if result.Stdout != "online" {
				t.Fatalf("stdout=%q", result.Stdout)
			}
			assertNoNetworkRecords(t, root)
		}) {
			return
		}
	}
}
