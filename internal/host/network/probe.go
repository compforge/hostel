package network

import (
	"context"
	"log"
	"time"

	"github.com/qiankunli/hostel/internal/host/network/netns"
)

func (m *Pool) probe(ctx context.Context) (netns.Backend, Status) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	b, probe := netns.Probe(ctx, m.store, m.mtu, m.publicGID, m.ports)
	report := Status{Available: b != nil && probe.Error == "", Backend: "shared", Probe: probe}
	report.Probe.DurationMS = time.Since(started).Milliseconds()
	if report.Available {
		report.Backend = "netns"
	} else {
		report.Reason = probe.Error
		report.Cause = probe.Cause
	}
	log.Printf("network: private_available=%t backend=%s stage=%s mtu=%d cause=%s reason=%q", report.Available, report.Backend, probe.Stage, m.mtu, report.Cause, report.Reason)
	return b, report
}
