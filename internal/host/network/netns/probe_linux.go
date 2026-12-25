//go:build linux

package netns

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/qiankunli/go-stdx/randx"
	hostel "github.com/qiankunli/hostel/internal"
	"github.com/qiankunli/hostel/internal/host/network/allocation"
	"github.com/qiankunli/hostel/internal/host/network/carrier"
	"github.com/qiankunli/hostel/internal/host/network/ports"
	hostprivilege "github.com/qiankunli/hostel/internal/host/privilege"
)

// Probe exercises a disposable namespace. A non-nil backend returned on
// failure owns unfinished cleanup and must be closed by its caller.
func Probe(ctx context.Context, store *allocation.Store, mtu, publicGID int, allocator *ports.Manager) (Backend, carrier.Probe) {
	probe := carrier.Probe{Stage: "tools", Cause: hostel.CauseCarrier}
	b := &linuxBackend{publicGID: publicGID, mtu: mtu, store: store, ports: allocator, prefix: "hn" + randx.Hex(4), endpoints: make(map[string]*linuxEndpoint)}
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
	b.resolvers, b.resolverOptions, err = carrier.ReadResolvers()
	if err != nil {
		probe.Err = hostel.WrapError(hostel.ErrUnavailable, "network probe "+probe.Stage, probe.Cause, err)
		probe.Error = probe.Err.Error()
		return nil, probe
	}
	probe.Stage = "capabilities"
	if err := carrier.CheckCapabilities(true); err != nil {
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

func probeConnectivity(ctx context.Context, ep Endpoint) error {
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
	_, err = carrier.Run(ctx, "", cmd.Path, cmd.Args[1:]...)
	_ = listener.Close()
	return errors.Join(err, <-served)
}
