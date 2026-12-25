//go:build linux

package netns

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"

	"github.com/qiankunli/hostel/internal/host/network/allocation"
	"github.com/qiankunli/hostel/internal/host/network/carrier"
	"github.com/qiankunli/hostel/internal/host/network/dns"
	"github.com/qiankunli/hostel/internal/host/network/egress"
)

type linuxEndpoint struct {
	mu                               sync.Mutex
	owner                            *linuxBackend
	name, link, peer                 string
	gateway, address                 netip.Addr
	dns                              *dns.Forwarder
	policy                           *egress.Controller
	namespace, device, table, config bool
	record                           *allocation.Record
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
	if _, err := carrier.Run(ctx, "", b.ip, "netns", "add", e.name); err != nil {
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
	e.dns = dns.NewForwarder(dns.Config{
		Listen: net.JoinHostPort(e.gateway.String(), "53"), Mode: "gateway", Upstreams: b.resolvers,
		Ports: b.ports, Owner: "network/" + e.name + "/dns",
	}, e.policy)
	if err := os.WriteFile(filepath.Join(dir, "resolv.conf"), []byte("nameserver "+e.gateway.String()+"\n"+b.resolverOptions), 0644); err != nil {
		return err
	}
	if _, err := carrier.Run(ctx, "", b.ip, "link", "add", e.link, "type", "veth", "peer", "name", e.peer); err != nil {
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
		if _, err := carrier.Run(ctx, "", b.ip, args...); err != nil {
			return err
		}
	}
	e.table = true
	if _, err := carrier.Run(ctx, e.rules(), b.nft, "-f", "-"); err != nil {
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

func (e *linuxEndpoint) DNSMonitor() *dns.Monitor { return e.dns.Monitor() }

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
		// Use the same idempotent path after partial creation and daemon restart.
		if err := Recover(ctx, *e.record); err != nil {
			return err
		}
		if err := e.owner.store.Remove(e.record); err != nil {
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
		if _, x := carrier.Run(ctx, "", e.owner.ip, "link", "del", e.link); x != nil {
			err = errors.Join(err, x)
		} else {
			e.device = false
		}
	}
	if e.table {
		// Delete the pair atomically so a failed cleanup can retry both tables.
		if x := carrier.DeleteTables(ctx, e.owner.nft, e.name); x != nil {
			err = errors.Join(err, fmt.Errorf("remove network filter and IPv4 NAT: %w", x))
		} else {
			e.table = false
		}
	}
	if e.namespace {
		if _, x := carrier.Run(ctx, "", e.owner.ip, "netns", "del", e.name); x != nil {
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
		e.owner.mu.Lock()
		delete(e.owner.endpoints, e.name)
		e.owner.mu.Unlock()
	}
	return err
}
