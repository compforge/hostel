package network

import (
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/qiankunli/hostel/internal/bed"
	hostnetwork "github.com/qiankunli/hostel/internal/host/network"
	"github.com/qiankunli/hostel/protocol"
)

// DNSStatus reads only allocation-local counters, never the policy lock or the resolver.
func (m *Manager) DNSStatus(b *bed.Bed) *protocol.DNSStatus {
	m.hookMu.Lock()
	a := m.allocations[b]
	var monitor *hostnetwork.DNSMonitor
	if a != nil {
		monitor = a.dns
	}
	m.hookMu.Unlock()
	if monitor == nil {
		return nil
	}
	s := monitor.Snapshot()
	return &s
}

func (m *Manager) observeDNS(b *bed.Bed, a *bedAllocation) {
	state := b.Status()
	name, id, backend := b.Name, b.ID.String(), state.Network.Egress.Backend
	var monitor *hostnetwork.DNSMonitor
	if p, ok := a.attachment.(hostnetwork.DNSProvider); ok {
		monitor = p.DNSMonitor()
	} else if p, ok := a.policy.(hostnetwork.DNSProvider); ok {
		monitor = p.DNSMonitor()
	}
	if monitor == nil {
		log.Printf("network.dns.unmanaged bed=%s id=%s isolation=%s backend=%s reason=no_forwarder", name, id, state.Network.Isolation.Level, backend)
		return
	}
	logNames := m.config.LogDNSNames
	monitor.SetFailureLogger(func(f protocol.DNSFailure, qname string) {
		logDNSFailure(name, id, backend, f, qname, logNames)
	})
	m.hookMu.Lock()
	a.dns = monitor
	a.dnsStarted = time.Now()
	m.hookMu.Unlock()
	s := monitor.Snapshot()
	log.Printf("network.dns.ready bed=%s id=%s isolation=%s backend=%s uid=%d mode=%s listen=%s upstreams=%v protocols=udp,tcp concurrency_limit=%d timeout_ms=%d", name, id, state.Network.Isolation.Level, backend, state.Privilege.UID, s.Mode, s.Listen, s.Upstreams, s.ConcurrencyLimit, s.TimeoutMS)
}

func logDNSFailure(name, id, backend string, f protocol.DNSFailure, qname string, logNames bool) {
	level := "WARN"
	if f.Reason == "nxdomain" {
		level = "INFO"
	}
	extra := ""
	if logNames && qname != "" {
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
