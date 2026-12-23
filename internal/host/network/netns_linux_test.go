//go:build linux

package network

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/qiankunli/hostel/internal/host/network/egress"
)

// Opt-in because this exercises real namespaces/firewall state. Run in a
// disposable container, not in the developer host's network namespace.
// +case:id=veth_startup_mtu,desc=`Start pools with detected and explicitly supplied MTUs`,expect=`Real ip route discovery succeeds, both kernel veth ends use the selected MTU, and Start preserves supplied values`
func TestLinuxNetwork(t *testing.T) {
	for _, tc := range []struct {
		name string
		mtu  int
	}{
		{"detected", 0},
		{"supplied-1300", 1300},
		{"supplied-1500", 1500},
	} {
		t.Run(tc.name, func(t *testing.T) { testLinuxNetwork(t, tc.mtu) })
	}
}

func testLinuxNetwork(t *testing.T, mtu int) {
	mode := os.Getenv("HOSTEL_NETWORK_TEST")
	if mode == "" {
		t.Skip("requires disposable Linux container; set HOSTEL_NETWORK_TEST=enabled or disabled")
	}
	m := New(0)
	if mtu != 0 {
		m.SetMTU(mtu)
	}
	if err := m.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := m.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	t.Logf("report: %+v", m.Status())
	if mode == "disabled" {
		if m.Status().Available || m.Status().Reason == "" {
			t.Fatal("expected honest disabled verdict")
		}
		return
	}
	if !m.Status().Available {
		t.Fatalf("network unavailable: %+v", m.Status())
	}
	if mtu == 0 {
		detected := DetectMTU(t.Context(), FallbackMTU)
		if detected.Source != "detected" {
			t.Fatalf("real ip route discovery must succeed: %+v", detected)
		}
		mtu = detected.Value
	}
	for _, id := range []string{"a", "b"} {
		if _, err := m.Acquire(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	// Read kernel state on both sides; a successful link command alone is insufficient.
	for _, id := range []string{"a", "b"} {
		ep := m.allocations[id].endpoint.(*linuxEndpoint)
		for _, args := range [][]string{
			{"-j", "link", "show", "dev", ep.link},
			{"-n", ep.name, "-j", "link", "show", "dev", ep.peer},
		} {
			out, err := run(t.Context(), "", ep.owner.ip, args...)
			if err != nil {
				t.Fatal(err)
			}
			var links []struct {
				MTU int `json:"mtu"`
			}
			if err := json.Unmarshal(out, &links); err != nil {
				t.Fatal(err)
			}
			if len(links) != 1 || links[0].MTU != mtu {
				t.Fatalf("allocation %s link %v: %s; want MTU %d", id, args, out, mtu)
			}
		}
	}
	var identities []string
	for _, id := range []string{"a", "b"} {
		cmd := exec.Command("readlink", "/proc/self/ns/net")
		if err := m.allocations[id].Enter(cmd); err != nil {
			t.Fatal(err)
		}
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		identities = append(identities, string(out))
	}
	if identities[0] == identities[1] {
		t.Fatal("Networks share a netns")
	}
	// Deny a fixture name locally to exercise the gateway without external DNS.
	if _, err := m.NetworkPolicy(t.Context(), "a", egress.PolicyMutation{Replace: &egress.Policy{DefaultAction: "allow", Egress: []egress.Rule{{Action: "deny", Target: "allowed.test"}}}}); err != nil {
		t.Fatal(err)
	}
	a := m.allocations["a"]
	for _, transport := range []string{"dns-udp", "dns-tcp"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestUIDPolicyProbe$")
		cmd.Env = append(os.Environ(), "HOSTEL_UID_PROBE="+transport, "HOSTEL_UID_ADDRESS="+net.JoinHostPort(a.Gateway(), "53"), "HOSTEL_UID_EXPECT=refuse")
		if err := a.Enter(cmd); err != nil {
			t.Fatal(err)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("gateway DNS: %v %s", err, out)
		}
	}
	if s := a.DNSMonitor().Snapshot(); s.Mode != "gateway" || s.Stats.PolicyDenied != 2 || s.Stats.Forwarded != 0 || m.allocations["b"].DNSMonitor().Snapshot().Stats.Received != 0 {
		t.Fatalf("gateway DNS: %+v", s)
	}
	// Namespace-to-host connectivity survives namespace entry and privilege drop.
	listener, err := net.Listen("tcp4", net.JoinHostPort(m.allocations["a"].Gateway(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		c, e := listener.Accept()
		if e == nil {
			_, _ = c.Write([]byte("hello"))
			_ = c.Close()
		}
	}()
	helper := exec.Command(os.Args[0], "-test.run=^TestNetworkSocketHelper$")
	helper.Env = append(os.Environ(), "HOSTEL_NETWORK_HELPER=client", "HOSTEL_NETWORK_ADDRESS="+listener.Addr().String())
	if err := m.allocations["a"].Enter(helper); err != nil {
		t.Fatal(err)
	}
	if out, err := helper.CombinedOutput(); err != nil || !strings.Contains(string(out), "hello") {
		t.Fatalf("gateway: %s %v", out, err)
	}
	// A listener in Network B must not be reachable from Network A.
	b := m.allocations["b"].endpoint.(*linuxEndpoint)
	address := net.JoinHostPort(b.address.String(), "18081")
	server := exec.Command(os.Args[0], "-test.run=^TestNetworkSocketHelper$")
	server.Env = append(os.Environ(), "HOSTEL_NETWORK_HELPER=server", "HOSTEL_NETWORK_ADDRESS="+address)
	if err := m.allocations["b"].Enter(server); err != nil {
		t.Fatal(err)
	}
	stdout, err := server.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Process.Kill(); _ = server.Wait() }()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("listener: %q %v", line, err)
	}
	client := exec.Command(os.Args[0], "-test.run=^TestNetworkSocketHelper$")
	client.Env = append(os.Environ(), "HOSTEL_NETWORK_HELPER=blocked", "HOSTEL_NETWORK_ADDRESS="+address)
	if err := m.allocations["a"].Enter(client); err != nil {
		t.Fatal(err)
	}
	if out, err := client.CombinedOutput(); err != nil {
		t.Fatalf("cross-network isolation: %s %v", out, err)
	}
}
func TestNetworkSocketHelper(t *testing.T) {
	mode := os.Getenv("HOSTEL_NETWORK_HELPER")
	if mode == "" {
		t.Skip("subprocess helper")
	}
	address := os.Getenv("HOSTEL_NETWORK_ADDRESS")
	if mode == "server" {
		l, err := net.Listen("tcp4", address)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		fmt.Println("ready")
		c, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write([]byte("hello"))
		_ = c.Close()
		return
	}
	c, err := net.DialTimeout("tcp4", address, time.Second)
	if mode == "blocked" {
		if err == nil {
			_ = c.Close()
			t.Fatal("cross-network connection succeeded")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 5)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(string(buf[:n]))
}

// +case:id=public_resolver_group,desc=`Prepare an old private netns parent and a new resolver directory`,expect=`A Bed with the Carrier group can list both directories and cannot write in either`
func TestResolverDirPublicGID(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires a root Linux test container")
	}
	root, err := os.MkdirTemp("", "resolver-group-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	if err := os.Chmod(root, 0755); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(root, "netns")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	const gid = 198888
	e := &linuxEndpoint{owner: &linuxBackend{publicGID: gid}}
	dir := filepath.Join(parent, "ns")
	if err := e.prepareResolverDir(dir); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{parent, dir} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0750 || info.Sys().(*syscall.Stat_t).Gid != gid {
			t.Fatalf("%s mode=%s gid=%d", path, info.Mode(), info.Sys().(*syscall.Stat_t).Gid)
		}
	}
	cmd := exec.Command("/bin/sh", "-ec", `ls "$1" "$2" >/dev/null && test ! -w "$1" && test ! -w "$2"`, "sh", parent, dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 200001, Gid: 200001, Groups: []uint32{gid}}}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Bed directory access: %v: %s", err, out)
	}
}
