package dns

import (
	"context"
	"fmt"
	"net/netip"

	wire "codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"
)

// Policy checks the original name before forwarding and the decoded records
// before replying. A nonempty reason denies the request. An error means that
// the policy could not install the grants and the client should retry.
type Policy interface {
	CheckQuery(name string) (revision uint64, reason string)
	CheckAnswer(ctx context.Context, revision uint64, records []Record) (reason string, err error)
}

// Record carries either a CNAME target or an address and its wire TTL.
type Record struct {
	CNAME string
	IP    netip.Addr
	TTL   uint32
}

func (q *query) errorResponse(code uint16) ([]byte, error) {
	reply := dnsutil.SetReply(new(wire.Msg), q.request)
	reply.Rcode = code
	reply.Security = false // A local error carries only the original question, with no OPT record.
	q.RCode = dnsutil.RcodeToString(code)
	if err := reply.Pack(); err != nil {
		return nil, err
	}
	return reply.Data, nil
}

func (q *query) refused(reason string) ([]byte, error) {
	q.fail("policy", reason)
	return q.errorResponse(wire.RcodeRefused)
}

// +spec=`Validate the entire response before learning addresses, then return the original wire message including negative-cache records.`
// +link=component://docs/network.md
func (d *Forwarder) exchange(ctx context.Context, q *query, payload []byte, upstream func() ([]byte, error)) ([]byte, error) {
	request := &wire.Msg{Data: payload}
	if err := request.Unpack(); err != nil {
		q.fail("query", "invalid_query")
		return nil, err
	}
	// Unpack can represent a missing question type or class as zero.
	if request.Response || len(request.Question) != 1 ||
		request.Question[0].Header().Class == 0 || wire.RRToType(request.Question[0]) == 0 {
		q.fail("query", "invalid_query")
		return nil, fmt.Errorf("network: expected one DNS question")
	}
	q.request = request
	name, qtype := dnsutil.Question(request)
	q.name = name
	q.QType = dnsutil.TypeToString(qtype)
	revision, reason := d.policy.CheckQuery(name)
	if reason != "" {
		return q.refused(reason)
	}
	data, err := upstream()
	if err != nil {
		return nil, err
	}
	answer := wire.Msg{Data: data}
	if err := answer.Unpack(); err != nil {
		q.fail("response", "invalid_response")
		return nil, err
	}
	if !answer.Response || answer.ID != request.ID || answer.Opcode != request.Opcode ||
		len(answer.Question) != 1 || *answer.Question[0].Header() != *request.Question[0].Header() ||
		wire.RRToType(answer.Question[0]) != qtype {
		q.fail("response", "invalid_response")
		return nil, fmt.Errorf("network: mismatched DNS response")
	}
	records, err := answerRecords(answer.Answer)
	if err != nil {
		q.fail("response", "invalid_response")
		return nil, err
	}
	reason, err = d.policy.CheckAnswer(ctx, revision, records)
	if err != nil {
		q.fail("learn", reason)
		return nil, err
	}
	if reason != "" {
		return q.refused(reason)
	}
	q.response(answer.Rcode)
	return data, nil
}

func answerRecords(answers []wire.RR) ([]Record, error) {
	records := make([]Record, 0, len(answers))
	for _, answer := range answers {
		var ip netip.Addr
		switch body := answer.(type) {
		case *wire.CNAME:
			records = append(records, Record{CNAME: body.Target})
			continue
		case *wire.A:
			ip = body.Addr
		case *wire.AAAA:
			ip = body.Addr.Unmap()
		default:
			continue
		}
		if !ip.IsValid() {
			return nil, fmt.Errorf("network: empty DNS address record")
		}
		records = append(records, Record{IP: ip, TTL: answer.Header().TTL})
	}
	return records, nil
}
