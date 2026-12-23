//go:build linux

package network

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/qiankunli/go-stdx/randx"
	hostel "github.com/qiankunli/hostel/internal"
	"github.com/qiankunli/hostel/internal/host/facts"
	"github.com/qiankunli/hostel/internal/host/network/egress"
	"github.com/qiankunli/hostel/internal/host/network/ports"
	hostprivilege "github.com/qiankunli/hostel/internal/host/privilege"
	"golang.org/x/sys/unix"
)

type linuxBackend struct {
	publicGID       int
	mtu             int
	store           *AllocationStore
	ports           *ports.Manager
	mu              sync.Mutex
	ip, nft         string
	prefix          string
	resolvers       []string
	resolverOptions string
	endpoints       map[string]*linuxEndpoint
}

type linuxEndpoint struct {
	mu                               sync.Mutex
	owner                            *linuxBackend
	name, link, peer                 string
	gateway, address                 netip.Addr
	dns                              *egress.DNSForwarder
	policy                           *egress.Controller
	namespace, device, table, config bool
	record                           *allocationRecord
}

func run(ctx context.Context, input, command string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if len(detail) > 1024 {
			detail = detail[:1024]
		}
		return nil, fmt.Errorf("%s %s: %w: %s", filepath.Base(command), strings.Join(args, " "), err, detail)
	}
	return out, nil
}

// +why=`Rule out missing capabilities before recording probe ownership: even rollback of an empty allocation needs nft access.`
func checkNetworkCapabilities(privateNetNS bool) error {
	process, caps := facts.ReadProcessFacts()
	if process.StatusReadError != "" {
		return fmt.Errorf("read effective capabilities: %s", process.StatusReadError)
	}
	if process.Capabilities.Effective == "" {
		return errors.New("CapEff missing from /proc/self/status")
	}
	var missing []string
	if caps&(1<<unix.CAP_NET_ADMIN) == 0 {
		missing = append(missing, "CAP_NET_ADMIN")
	}
	if privateNetNS && caps&(1<<unix.CAP_SYS_ADMIN) == 0 {
		missing = append(missing, "CAP_SYS_ADMIN")
	}
	if len(missing) != 0 {
		return fmt.Errorf("missing effective capabilities: %s", strings.Join(missing, ", "))
	}
	return nil
}

func probeBackendWithStore(ctx context.Context, store *AllocationStore, mtu, publicGID int, allocator ...*ports.Manager) (backend, Probe) {
	probe := Probe{Stage: "tools", Cause: hostel.CauseCarrier}
	b := &linuxBackend{publicGID: publicGID, mtu: mtu, store: store, prefix: "hn" + randx.Hex(4), endpoints: make(map[string]*linuxEndpoint)}
	if len(allocator) > 0 {
		b.ports = allocator[0]
	}
	var err error
	for _, tool := range []struct {
		name string
		path *string
	}{{"ip", &b.ip}, {"nft", &b.nft}} {
		*tool.path, err = exec.LookPath(tool.name)
		if err != nil {
			probe.Err = hostel.WrapError(hostel.ErrUnavailable, "network probe "+probe.Stage, probe.Cause, err)
			probe.Error = probe.Err.Error()
			return nil, probe
		}
	}
	probe.Stage = "forwarding"
	if err := checkForwarding("/proc/sys/net/ipv4/ip_forward"); err != nil {
		probe.Err = hostel.WrapError(hostel.ErrUnavailable, "network probe "+probe.Stage, probe.Cause, err)
		probe.Error = probe.Err.Error()
		probe.Cause = hostel.CauseOf(err)
		return nil, probe
	}
	probe.Stage = "dns"
	b.resolvers, b.resolverOptions, err = readResolvers()
	if err != nil {
		probe.Err = hostel.WrapError(hostel.ErrUnavailable, "network probe "+probe.Stage, probe.Cause, err)
		probe.Error = probe.Err.Error()
		return nil, probe
	}
	probe.Stage = "capabilities"
	if err := checkNetworkCapabilities(true); err != nil {
		probe.Err = hostel.WrapError(hostel.ErrUnavailable, "network probe "+probe.Stage, probe.Cause, err)
		probe.Error = probe.Err.Error()
		return nil, probe
	}
	probe.Cause = hostel.CauseUnknown
	probe.Attempted = true
	probe.Stage = "namespace_network"
	ep, err := b.Create(ctx, "probe")
	if err == nil {
		probe.Stage = "execution"
		// Exercise the SAME namespace entry and capability drop as wrapped commands.
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "readlink /proc/self/ns/net; cat /proc/self/status")
		err = hostprivilege.WrapCredentials(cmd, os.Geteuid(), os.Getegid(), hostprivilege.DefaultGroups())
		var out []byte
		if err == nil {
			ep.Wrap(cmd)
			out, err = cmd.CombinedOutput()
		}
		if err == nil {
			own, _ := os.Readlink("/proc/self/ns/net")
			if strings.HasPrefix(string(out), own+"\n") || !strings.Contains(string(out), "CapEff:\t0000000000000000") {
				err = hostel.WrapError(hostel.ErrPreparationFailed, "network namespace execution", hostel.CauseBed, errors.New("namespace entry or capability drop was not effective"))
			}
		}
	}

	if err == nil {
		probe.Stage = "connectivity"
		err = probeConnectivity(ctx, ep)
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	cleanupErr := b.Close(cleanupCtx)
	cancel()
	err = errors.Join(err, cleanupErr)
	probe.Cause = hostel.CauseOf(err)
	if err != nil {
		probe.Err = hostel.WrapError(hostel.ErrUnavailable, "network probe "+probe.Stage, probe.Cause, err)
		probe.Error = probe.Err.Error()
		if cleanupErr != nil {
			return b, probe
		}
		return nil, probe
	}
	probe.Stage = "ready"
	probe.Cause = ""
	return b, probe
}

func (b *linuxBackend) Create(ctx context.Context, key string) (endpoint, error) {
	gateway, address, err := b.allocate(ctx)
	if err != nil {
		return nil, err
	}
	suffix := randx.Hex(2)
	ep := &linuxEndpoint{owner: b, name: b.prefix + suffix, link: b.prefix + suffix, peer: "np" + randx.Hex(4), gateway: gateway, address: address}
	ep.record, err = b.store.Add(allocationRecord{Kind: "netns", Key: key, Name: ep.name, Link: ep.link, Peer: ep.peer})
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.endpoints[ep.name] = ep
	b.mu.Unlock()
	if err = ep.create(ctx); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		cleanupErr := ep.Close(cleanupCtx)
		cancel()
		return nil, errors.Join(err, cleanupErr)
	}
	return ep, nil
}

// Allocate only unused connected /30s. Never replace an existing host route.
// 198.18/15 is benchmark space, not an assumed globally free private subnet.
func (b *linuxBackend) allocate(ctx context.Context) (netip.Addr, netip.Addr, error) {
	out, err := run(ctx, "", b.ip, "-j", "-4", "route", "show", "table", "all")
	if err != nil {
		return netip.Addr{}, netip.Addr{}, err
	}
	var routes []struct {
		Dst string `json:"dst"`
	}
	if err = json.Unmarshal(out, &routes); err != nil {
		return netip.Addr{}, netip.Addr{}, err
	}
	for n := uint32(0); n < 32768; n++ {
		raw := uint32(198)<<24 | uint32(18)<<16 | n<<2
		bytes := [4]byte{byte(raw >> 24), byte(raw >> 16), byte(raw >> 8), byte(raw)}
		subnet := netip.PrefixFrom(netip.AddrFrom4(bytes), 30)
		busy := false
		for _, route := range routes {
			if route.Dst == "default" || route.Dst == "0.0.0.0/0" {
				continue
			}
			p, e := netip.ParsePrefix(route.Dst)
			if e != nil {
				if addr, e := netip.ParseAddr(route.Dst); e == nil {
					p = netip.PrefixFrom(addr, 32)
				}
			}
			if p.IsValid() && subnet.Overlaps(p) {
				busy = true
				break
			}
		}
		if !busy {
			return subnet.Addr().Next(), subnet.Addr().Next().Next(), nil
		}
	}
	return netip.Addr{}, netip.Addr{}, hostel.WrapError(hostel.ErrLimitExceeded, "network address allocation", hostel.CauseResource, errors.New("no unused /30 network in 198.18.0.0/15"))
}

// +spec=`Beds can list resolver directories but cannot create or replace resolver entries.`
// +link=component://docs/isolation.md
func (e *linuxEndpoint) prepareResolverDir(dir string) error {
	parent := filepath.Dir(dir)
	if err := os.Mkdir(parent, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	// Older carriers may already have a 0700 parent. Preserve an accessible
	// system directory and only prepare the endpoint we just allocated.
	info, err := os.Lstat(parent)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("resolver parent %s must be a daemon-owned directory without group or other write access", parent)
	}
	gid := e.owner.publicGID
	parentGID := int(info.Sys().(*syscall.Stat_t).Gid)
	access := info.Mode().Perm()
	if parentGID == gid && access&0050 != 0050 || parentGID != gid && access&0005 != 0005 {
		if err := os.Chown(parent, -1, gid); err != nil {
			return err
		}
		if err := os.Chmod(parent, info.Mode()|0050); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	e.config = true // Close owns cleanup even if the following grant fails.
	if err := os.Chown(dir, -1, gid); err != nil {
		return err
	}
	return os.Chmod(dir, 0750)
}

// +spec=`Both veth ends use the startup MTU before either link is brought up.`
// +link=component://docs/network.md
func (e *linuxEndpoint) create(ctx context.Context) error {
	b := e.owner
	if _, err := run(ctx, "", b.ip, "netns", "add", e.name); err != nil {
		return err
	}
	e.namespace = true
	// ip netns exec gives every process a private resolver view, including suite.
	dir := filepath.Join("/etc/netns", e.name)
	if err := e.prepareResolverDir(dir); err != nil {
		return fmt.Errorf("prepare resolver directory %s for public gid %d: %w", dir, b.publicGID, err)
	}
	initial := egress.Policy{DefaultAction: "allow"}
	e.policy = egress.NewController(initial, e.applyPolicy, e.learnDNS)
	e.dns = egress.NewDNSForwarder(egress.DNSConfig{
		Listen: net.JoinHostPort(e.gateway.String(), "53"), Mode: "gateway", Upstreams: b.resolvers,
		Ports: b.ports, Owner: "network/" + e.name + "/dns",
	}, e.policy)
	if err := os.WriteFile(filepath.Join(dir, "resolv.conf"), []byte("nameserver "+e.gateway.String()+"\n"+b.resolverOptions), 0644); err != nil {
		return err
	}
	if _, err := run(ctx, "", b.ip, "link", "add", e.link, "type", "veth", "peer", "name", e.peer); err != nil {
		return err
	}
	e.device = true
	for _, args := range [][]string{
		{"link", "set", e.link, "mtu", strconv.Itoa(b.mtu)},
		{"link", "set", e.peer, "mtu", strconv.Itoa(b.mtu)},
		{"link", "set", e.peer, "netns", e.name},
		{"addr", "add", e.gateway.String() + "/30", "dev", e.link},
		{"link", "set", e.link, "up"},
		{"-n", e.name, "addr", "add", e.address.String() + "/30", "dev", e.peer},
		{"-n", e.name, "link", "set", e.peer, "up"},
		{"-n", e.name, "link", "set", "lo", "up"},
		{"-n", e.name, "route", "add", "default", "via", e.gateway.String()},
	} {
		if _, err := run(ctx, "", b.ip, args...); err != nil {
			return err
		}
	}
	e.table = true
	if _, err := run(ctx, e.rules(), b.nft, "-f", "-"); err != nil {
		return fmt.Errorf("install network filter and IPv4 NAT: %w", err)
	}
	if err := e.applyPolicy(ctx, initial); err != nil {
		return err
	}
	if err := e.dns.Start(); err != nil {
		return err
	}
	return nil
}

// Scope every host rule to this veth. Existing CNI/firewall policy remains in
// force; these tables cannot override a drop in another base chain.
// +why=`IPv4 NAT uses the ip family so Linux 4.19 does not need inet NAT (added in 5.2). Keep inet filtering to block IPv6 on the same veth; install both tables in one nft transaction.`
func (e *linuxEndpoint) rules() string {
	return fmt.Sprintf(`table inet %s {
 chain forward { type filter hook forward priority -10; policy accept;
  iifname "%s" meta nfproto ipv6 drop
  oifname "%s" meta nfproto ipv6 drop
  iifname "%s" ip saddr != %s drop
  iifname "%s" ip daddr 198.18.0.0/15 drop
  oifname "%s" ct state established,related accept
  oifname "%s" drop
 }
}
table ip %s {
 chain nat { type nat hook postrouting priority srcnat; policy accept;
  ip saddr %s oifname != "%s" masquerade
 }
}
`, e.name, e.link, e.link, e.link, e.address, e.link, e.link, e.link, e.name, e.address, e.link)
}

func (e *linuxEndpoint) Wrap(cmd *exec.Cmd) {
	// Enter before filesystem isolation. The complete execution environment
	// performs identity changes and final privilege dropping inside this wrapper.
	args := []string{e.owner.ip, "netns", "exec", e.name, cmd.Path}
	cmd.Args = append(args, cmd.Args[1:]...)
	cmd.Path = e.owner.ip
}
func (e *linuxEndpoint) Gateway() string { return e.gateway.String() }
func (e *linuxEndpoint) ResolverPath() string {
	return filepath.Join("/etc/netns", e.name, "resolv.conf")
}

func (e *linuxEndpoint) Address() string { return e.address.String() }

func (e *linuxEndpoint) DNSMonitor() *egress.DNSMonitor { return e.dns.DNSMonitor() }

func (e *linuxEndpoint) Close(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	var err error
	if e.policy != nil {
		e.policy.Fence()
	}
	if e.dns != nil {
		e.dns.Close()
	}
	if e.record != nil {
		if err := e.owner.store.cleanupRecorded(ctx, e.record); err != nil {
			return err
		}
		e.owner.mu.Lock()
		delete(e.owner.endpoints, e.name)
		e.owner.mu.Unlock()
		e.record = nil
		e.namespace, e.device, e.table, e.config = false, false, false, false
		return nil
	}
	if e.device {
		if _, x := run(ctx, "", e.owner.ip, "link", "del", e.link); x != nil {
			err = errors.Join(err, x)
		} else {
			e.device = false
		}
	}
	if e.table {
		// Delete the pair atomically so a failed cleanup can retry both tables.
		rules := deleteTables(e.name)
		if _, x := run(ctx, rules, e.owner.nft, "-f", "-"); x != nil {
			err = errors.Join(err, fmt.Errorf("remove network filter and IPv4 NAT: %w", x))
		} else {
			e.table = false
		}
	}
	if e.namespace {
		if _, x := run(ctx, "", e.owner.ip, "netns", "del", e.name); x != nil {
			err = errors.Join(err, x)
		} else {
			e.namespace = false
		}
	}
	if e.config {
		if x := os.RemoveAll(filepath.Join("/etc/netns", e.name)); x != nil {
			err = errors.Join(err, x)
		} else {
			e.config = false
		}
	}
	if err == nil {
		err = e.owner.store.Remove(e.record)
	}
	if err == nil {
		e.owner.mu.Lock()
		delete(e.owner.endpoints, e.name)
		e.owner.mu.Unlock()
	}
	return err
}
func (b *linuxBackend) Close(ctx context.Context) error {
	b.mu.Lock()
	endpoints := make([]*linuxEndpoint, 0, len(b.endpoints))
	for _, endpoint := range b.endpoints {
		endpoints = append(endpoints, endpoint)
	}
	b.mu.Unlock()
	var err error
	for _, endpoint := range endpoints {
		err = errors.Join(err, endpoint.Close(ctx))
	}
	return err
}

func readResolvers() ([]string, string, error) {
	data, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return nil, "", err
	}
	var resolvers []string
	var options strings.Builder
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) >= 2 && fields[0] == "nameserver" {
			if ip, err := netip.ParseAddr(fields[1]); err == nil {
				resolvers = append(resolvers, net.JoinHostPort(ip.String(), "53"))
			}
		} else if fields[0] == "search" || fields[0] == "domain" || fields[0] == "options" {
			options.WriteString(line + "\n")
		}
	}
	if len(resolvers) == 0 {
		return nil, "", errors.New("no nameservers in /etc/resolv.conf")
	}
	return resolvers, options.String(), nil
}

func probeConnectivity(ctx context.Context, ep endpoint) error {
	var listener net.Listener
	var err error
	if e, ok := ep.(*linuxEndpoint); ok && e.owner.ports != nil {
		var allocation *ports.Allocation
		allocation, listener, err = e.owner.ports.Listen("network/"+e.name+"/probe", net.JoinHostPort(ep.Gateway(), "0"))
		if err == nil {
			defer allocation.Release()
		}
	} else {
		listener, err = net.Listen("tcp4", net.JoinHostPort(ep.Gateway(), "0"))
	}
	if err != nil {
		return err
	}
	defer listener.Close()
	served := make(chan error, 1)
	go func() {
		c, e := listener.Accept()
		if e == nil {
			_ = c.SetDeadline(time.Now().Add(time.Second))
			_, e = c.Write([]byte("hostel-network\n"))
			_ = c.Close()
		}
		served <- e
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	// Only generated IP/port values enter this shell; no caller input does.
	cmd := exec.Command("/bin/bash", "-c", fmt.Sprintf("exec 3<>/dev/tcp/%s/%d; IFS= read -r result <&3; test \"$result\" = hostel-network", ep.Gateway(), port))
	ep.Wrap(cmd)
	_, err = run(ctx, "", cmd.Path, cmd.Args[1:]...)
	_ = listener.Close()
	return errors.Join(err, <-served)
}
