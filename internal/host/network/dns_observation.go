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

// DNSMonitor belongs to one forwarder. Only fixed failure reasons enter the
// rate limiter. Names are transient and never enter the published snapshot.
type DNSMonitor struct {
	mu         sync.Mutex
	status     protocol.DNSStatus
	lastLog    map[string]time.Time
	logFailure func(protocol.DNSFailure, string)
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

func (m *DNSMonitor) SetFailureLogger(logFailure func(protocol.DNSFailure, string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logFailure = logFailure
}

func (m *DNSMonitor) Snapshot() protocol.DNSStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.status
	s.Upstreams = slices.Clone(s.Upstreams)
	if s.LastFailure != nil {
		f := *s.LastFailure
		s.LastFailure = &f
	}
	return s
}

type dnsQuery struct {
	started time.Time
	protocol.DNSFailure
	name string
}

func newDNSQuery(transport string) *dnsQuery {
	return &dnsQuery{started: time.Now(), DNSFailure: protocol.DNSFailure{Protocol: transport}}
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
	f := q.DNSFailure
	f.Time = time.Now()
	f.DurationMS = f.Time.Sub(q.started).Milliseconds()
	m.status.LastFailure = &f
	logFailure := m.logFailure
	if logFailure == nil || f.Time.Sub(m.lastLog[f.Reason]) < time.Minute {
		m.mu.Unlock()
		return
	}
	if m.lastLog == nil {
		m.lastLog = make(map[string]time.Time)
	}
	m.lastLog[f.Reason] = f.Time
	m.mu.Unlock()
	logFailure(f, q.name)
}
