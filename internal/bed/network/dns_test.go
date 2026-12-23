package network

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"

	"github.com/qiankunli/hostel/internal/bed"
	hostnetwork "github.com/qiankunli/hostel/internal/host/network"
	"github.com/qiankunli/hostel/protocol"
)

type observedAttachment struct {
	orderedPolicies
	monitor hostnetwork.DNSMonitor
}

func (p *observedAttachment) Acquire(context.Context, string) (Attachment, error) { return p, nil }
func (p *observedAttachment) DNSMonitor() *hostnetwork.DNSMonitor                 { return &p.monitor }

func TestDNSLifecycle(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	m := WithProvider(&observedAttachment{}, bed.NewOwners().Network)
	b := bed.New("demo", "bed-1", bed.Spec{})
	if err := m.Prepare(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if s := m.BedStatus(b, b.Status().Network).DNS; s == nil || s.Stats.Received != 0 {
		t.Fatalf("before traffic: %+v", s)
	}
	for range 2 {
		if err := m.Release(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	if dns := m.BedStatus(b, b.Status().Network).DNS; dns == nil || dns.State != protocol.DNSReleased {
		t.Fatalf("released state: %+v", dns)
	}
	if !strings.Contains(logs.String(), "network.dns.ready bed=demo id=bed-1") || strings.Count(logs.String(), "network.dns.summary bed=demo id=bed-1") != 1 || !strings.Contains(logs.String(), `"received":0`) {
		t.Fatalf("release: %s", logs.String())
	}
}

func TestDNSFailureLogsQueryName(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	f := hostnetwork.DNSFailure{Stage: "upstream", Reason: "nxdomain", RCode: "NXDOMAIN"}
	logDNSFailure("demo", "bed-1", "uid_nft", f, "service.test.")
	if !strings.Contains(logs.String(), `qname="service.test."`) || !strings.Contains(logs.String(), "INFO network.dns.query") {
		t.Fatal(logs.String())
	}
	logs.Reset()
	logDNSFailure("demo", "bed-1", "netns_nft", hostnetwork.DNSFailure{Stage: "upstream", Reason: "timeout"}, "name\n.test.")
	if !strings.Contains(logs.String(), `qname="name\n.test."`) || strings.Count(logs.String(), "\n") != 1 {
		t.Fatal(logs.String())
	}
}

func TestDNSWithoutMonitor(t *testing.T) {
	m := WithProvider(nil, bed.NewOwners().Network)
	b := bed.New("demo", "bed-1", bed.Spec{})
	for egress, want := range map[protocol.EgressState]protocol.DNSState{
		protocol.EgressPending:    protocol.DNSPending,
		protocol.EgressUnenforced: protocol.DNSUnmanaged,
		protocol.EgressUnknown:    protocol.DNSUnknown,
		protocol.EgressEnforced:   protocol.DNSUnknown,
	} {
		n := protocol.NetworkStatus{Egress: protocol.EgressStatus{State: egress}}
		if got := m.BedStatus(b, n).DNS; got == nil || got.Mode != "none" || got.State != want {
			t.Errorf("egress=%s: %+v", egress, got)
		}
	}
}
