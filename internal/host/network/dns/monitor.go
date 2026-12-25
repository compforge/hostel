package dns

import (
	"slices"
	"sync"
	"time"

	wire "codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"
	"github.com/qiankunli/hostel/protocol"
)

// Settings and Failure are log context only. Keep them out of Bed snapshots.
type Settings struct {
	Listen           string
	Upstreams        []string
	ConcurrencyLimit int
	TimeoutMS        int64
}

type Failure struct {
	Stage, Reason, Protocol, QType, Upstream, RCode string
	DurationMS                                      int64
}

// Monitor belongs to one forwarder. Only fixed failure reasons enter the
// rate limiter. Names are transient and never enter the published snapshot.
type Monitor struct {
	mu         sync.Mutex
	settings   Settings
	status     protocol.DNSStatus
	lastLog    map[string]time.Time
	logFailure func(Failure, string)
}

type Provider interface {
	DNSMonitor() *Monitor
}

func (m *Monitor) SetFailureLogger(logFailure func(Failure, string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logFailure = logFailure
}

func (m *Monitor) Snapshot() protocol.DNSStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

// Settings is read once when the allocation is bound to its owner.
func (m *Monitor) Settings() Settings {
	s := m.settings
	s.Upstreams = slices.Clone(s.Upstreams)
	return s
}

func (m *Monitor) setState(state protocol.DNSState) {
	m.mu.Lock()
	m.status.State = state
	m.mu.Unlock()
}

type query struct {
	started time.Time
	Failure
	name    string
	request *wire.Msg
}

func newQuery(transport string) *query {
	return &query{started: time.Now(), Failure: Failure{Protocol: transport}}
}

func (q *query) fail(stage, reason string) {
	q.Stage, q.Reason = stage, reason
}

func (q *query) response(code uint16) {
	if code == wire.RcodeSuccess {
		return
	}
	q.RCode = dnsutil.RcodeToString(code)
	switch code {
	case wire.RcodeNameError:
		q.fail("upstream", "nxdomain")
	case wire.RcodeServerFailure:
		q.fail("upstream", "servfail")
	case wire.RcodeRefused:
		q.fail("upstream", "refused")
	default:
		q.fail("upstream", "other_rcode")
	}
}

// +spec=`Count every failure before sampling. Never run logging callbacks under the policy or monitor lock.`
// +link=component://docs/observability.md
func (m *Monitor) record(q *query) {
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
	f := q.Failure
	f.DurationMS = now.Sub(q.started).Milliseconds()
	logFailure(f, q.name)
}
