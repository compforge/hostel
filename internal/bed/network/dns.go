package network

import (
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/qiankunli/hostel/internal/bed"
	"github.com/qiankunli/hostel/internal/host/network/dns"
	"github.com/qiankunli/hostel/protocol"
)

// BedStatus adds live counters to the Bed snapshot without taking a policy lock or probing DNS.
func (m *Manager) BedStatus(b *bed.Bed, snapshot bed.NetworkStatus) protocol.NetworkStatus {
	status := protocol.NetworkStatus{Isolation: snapshot.Isolation, Egress: snapshot.Egress.EgressSummary}
	m.hookMu.Lock()
	a := m.allocations[b]
	var monitor *dns.Monitor
	if a != nil {
		monitor = a.dns
	}
	m.hookMu.Unlock()
	if monitor != nil {
		dns := monitor.Snapshot()
		status.DNS = &dns
		return status
	}
	// No bound monitor. Do not claim a working listener for an unobserved allocation.
	dns := protocol.DNSStatus{Mode: "none"}
	switch status.Egress.State {
	case protocol.EgressPending:
		dns.State = protocol.DNSPending
	case protocol.EgressUnenforced:
		dns.State = protocol.DNSUnmanaged
	case protocol.EgressReleased:
		dns.State = protocol.DNSReleased
	case protocol.EgressEnforced:
		dns.State = protocol.DNSUnknown
		if a != nil && status.Egress.Backend == "uid_nft" && status.Isolation.Level == string(Shared) {
			dns.Mode, dns.State = "inherited", protocol.DNSUnmanaged
		}
	case protocol.EgressUnknown:
		dns.State = protocol.DNSUnknown
	default:
		return status
	}
	status.DNS = &dns
	return status
}

func (m *Manager) observeDNS(b *bed.Bed, a *bedAllocation) {
	state := b.Status()
	name, id, backend := b.Name, b.ID.String(), state.Network.Egress.Backend
	var monitor *dns.Monitor
	if p, ok := a.attachment.(dns.Provider); ok {
		monitor = p.DNSMonitor()
	} else if p, ok := a.policy.(dns.Provider); ok {
		monitor = p.DNSMonitor()
	}
	// Prepare, policy changes and release are serialized by the allocation.
	if a.dns == monitor && !a.dnsStarted.IsZero() {
		return
	}
	a.logDNSSummary(b)
	m.hookMu.Lock()
	a.dns = monitor
	a.dnsStarted = time.Now()
	m.hookMu.Unlock()
	if monitor == nil {
		log.Printf("network.dns.unmanaged bed=%s id=%s isolation=%s backend=%s reason=no_forwarder", name, id, state.Network.Isolation.Level, backend)
		return
	}
	monitor.SetFailureLogger(func(f dns.Failure, qname string) {
		logDNSFailure(name, id, backend, f, qname)
	})
	s := monitor.Settings()
	log.Printf("network.dns.ready bed=%s id=%s isolation=%s backend=%s uid=%d mode=%s listen=%s upstreams=%v protocols=udp,tcp concurrency_limit=%d timeout_ms=%d", name, id, state.Network.Isolation.Level, backend, state.Privilege.UID, monitor.Snapshot().Mode, s.Listen, s.Upstreams, s.ConcurrencyLimit, s.TimeoutMS)
}

func logDNSFailure(name, id, backend string, f dns.Failure, qname string) {
	level := "WARN"
	if f.Reason == "nxdomain" {
		level = "INFO"
	}
	extra := ""
	if qname != "" {
		extra = fmt.Sprintf(" qname=%q", qname)
	}
	log.Printf("%s network.dns.query bed=%s id=%s backend=%s protocol=%s qtype=%s upstream=%s stage=%s reason=%s rcode=%s duration_ms=%d%s", level, name, id, backend, f.Protocol, f.QType, f.Upstream, f.Stage, f.Reason, f.RCode, f.DurationMS, extra)
}

// +spec=`After the listeners stop and all handlers drain, retain a final snapshot even for zero queries.`
func (a *bedAllocation) logDNSSummary(b *bed.Bed) {
	if a.dns == nil {
		return
	}
	snapshot := a.dns.Snapshot()
	data, _ := json.Marshal(snapshot)
	log.Printf("network.dns.summary bed=%s id=%s backend=%s lifetime_ms=%d dns=%s", b.Name, b.ID.String(), b.Status().Network.Egress.Backend, time.Since(a.dnsStarted).Milliseconds(), data)
}
