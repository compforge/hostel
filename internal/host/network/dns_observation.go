package network

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/qiankunli/hostel/protocol"
	"golang.org/x/net/dns/dnsmessage"
)

const dnsTimeout = 2 * time.Second

// DNSSettings and DNSFailure are log context only. Keep them out of Bed snapshots.
type DNSSettings struct {
	Listen           string
	Upstreams        []string
	ConcurrencyLimit int
	TimeoutMS        int64
}

type DNSFailure struct {
	Stage, Reason, Protocol, QType, Upstream, RCode string
	DurationMS                                      int64
}

// DNSMonitor belongs to one forwarder. Only fixed failure reasons enter the
// rate limiter. Names are transient and never enter the published snapshot.
type DNSMonitor struct {
	mu         sync.Mutex
	settings   DNSSettings
	status     protocol.DNSStatus
	lastLog    map[string]time.Time
	logFailure func(DNSFailure, string)
}

type DNSProvider interface {
	DNSMonitor() *DNSMonitor
}

func (a *attachment) DNSMonitor() *DNSMonitor {
	if p, ok := a.endpoint.(DNSProvider); ok {
		return p.DNSMonitor()
	}
	return nil
}

func (m *DNSMonitor) SetFailureLogger(logFailure func(DNSFailure, string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logFailure = logFailure
}

func (m *DNSMonitor) Snapshot() protocol.DNSStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

// Settings is read once when the allocation is bound to its owner.
func (m *DNSMonitor) Settings() DNSSettings {
	s := m.settings
	s.Upstreams = slices.Clone(s.Upstreams)
	return s
}

func (m *DNSMonitor) setState(state protocol.DNSState) {
	m.mu.Lock()
	m.status.State = state
	m.mu.Unlock()
}

type dnsQuery struct {
	started time.Time
	DNSFailure
	name string
}

func newDNSQuery(transport string) *dnsQuery {
	return &dnsQuery{started: time.Now(), DNSFailure: DNSFailure{Protocol: transport}}
}

func (q *dnsQuery) fail(stage, reason string) {
	q.Stage, q.Reason = stage, reason
}

func (q *dnsQuery) refused(query dnsmessage.Message, reason string) ([]byte, error) {
	q.fail("policy", reason)
	q.RCode = "REFUSED"
	return refusedDNS(query)
}

func (q *dnsQuery) question(question dnsmessage.Question) {
	q.name = question.Name.String()
	q.QType = strings.TrimPrefix(question.Type.String(), "Type")
}

func (q *dnsQuery) response(code dnsmessage.RCode) {
	switch code {
	case dnsmessage.RCodeSuccess:
		return
	case dnsmessage.RCodeNameError:
		q.RCode = "NXDOMAIN"
		q.fail("upstream", "nxdomain")
	case dnsmessage.RCodeServerFailure:
		q.RCode = "SERVFAIL"
		q.fail("upstream", "servfail")
	case dnsmessage.RCodeRefused:
		q.RCode = "REFUSED"
		q.fail("upstream", "refused")
	default:
		q.RCode = code.String()
		q.fail("upstream", "other_rcode")
	}
}

// +spec=`Count every failure before sampling. Never run logging callbacks under the policy or monitor lock.`
// +link=component://docs/observability.md
func (m *DNSMonitor) record(q *dnsQuery) {
	if q.Stage == "" {
		return
	}
	m.mu.Lock()
	s := &m.status.Stats
	switch q.Stage {
	case "admission":
		s.OverloadDropped++
	case "query":
		s.InvalidQuery++
	case "policy":
		s.PolicyDenied++
	case "upstream":
		switch q.Reason {
		case "timeout":
			s.UpstreamTimeout++
		case "transport_error":
			s.UpstreamTransportError++
		case "nxdomain":
			s.UpstreamNXDomain++
		case "servfail":
			s.UpstreamServFail++
		case "refused":
			s.UpstreamRefused++
		default:
			s.UpstreamOtherError++
		}
	case "response":
		s.InvalidResponse++
	case "learn":
		s.LearnFailed++
	case "reply":
		s.ReplyFailed++
	}
	now := time.Now()
	logFailure := m.logFailure
	if logFailure == nil || now.Sub(m.lastLog[q.Reason]) < time.Minute {
		m.mu.Unlock()
		return
	}
	if m.lastLog == nil {
		m.lastLog = make(map[string]time.Time)
	}
	m.lastLog[q.Reason] = now
	m.mu.Unlock()
	f := q.DNSFailure
	f.DurationMS = now.Sub(q.started).Milliseconds()
	logFailure(f, q.name)
}
