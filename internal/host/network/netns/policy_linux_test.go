//go:build linux

package netns

import (
	"context"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/qiankunli/hostel/internal/host/network/carrier"
	"github.com/qiankunli/hostel/internal/host/network/egress"
	hostprivilege "github.com/qiankunli/hostel/internal/host/privilege"
)

func TestLinuxPolicySeparatesNetworksAndRevokesAccess(t *testing.T) {
	if os.Getenv("HOSTEL_NETWORK_TEST") != "enabled" {
		t.Skip("requires disposable privileged Linux container")
	}
	backend, probe := Probe(t.Context(), nil, carrier.DetectMTU(t.Context(), carrier.FallbackMTU).Value, hostprivilege.DefaultPublicGID, nil)
	if backend == nil || probe.Error != "" {
		t.Fatalf("network unavailable: %+v", probe)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := backend.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	create := func(key string) *linuxEndpoint {
		t.Helper()
		ep, err := backend.Create(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		return ep.(*linuxEndpoint)
	}
	a, b := create("policy-a"), create("policy-b")
	if _, err := a.Update(t.Context(), egress.PolicyMutation{Replace: &egress.Policy{DefaultAction: "deny"}}); err != nil {
		t.Fatal(err)
	}
	blocked, cancel := context.WithTimeout(t.Context(), time.Second)
	err := probeConnectivity(blocked, a)
	cancel()
	if err == nil {
		t.Fatal("deny-all allowed Network A to connect")
	}
	if err := probeConnectivity(t.Context(), b); err != nil {
		t.Fatalf("Network A policy affected Network B: %v", err)
	}
	if _, err := a.Update(t.Context(), egress.PolicyMutation{Merge: []egress.Rule{{Action: "allow", Target: a.gateway.String()}}}); err != nil {
		t.Fatal(err)
	}
	if err := probeConnectivity(t.Context(), a); err != nil {
		t.Fatalf("allow rule did not apply: %v", err)
	}
	if _, err := a.Update(t.Context(), egress.PolicyMutation{Remove: []string{a.gateway.String()}}); err != nil {
		t.Fatal(err)
	}
	blocked, cancel = context.WithTimeout(t.Context(), time.Second)
	err = probeConnectivity(blocked, a)
	cancel()
	if err == nil {
		t.Fatal("deleted allow rule still permits traffic")
	}
	// Exercise the real nft set syntax twice, including duplicate DNS answers.
	for range 2 {
		if err := a.learnDNS(t.Context(), []egress.DNSAddress{{IP: netip.MustParseAddr("203.0.113.1"), TTL: 30}}); err != nil {
			t.Fatal(err)
		}
	}
}
