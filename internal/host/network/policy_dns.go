package network

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"
)

type dnsAddress struct {
	IP  netip.Addr
	TTL uint32
}

func (q *dnsQuery) errorResponse(code uint16) ([]byte, error) {
	reply := dnsutil.SetReply(new(dns.Msg), q.request)
	reply.Rcode = code
	reply.Security = false // A local error carries only the original question, with no OPT record.
	q.RCode = dnsutil.RcodeToString(code)
	if err := reply.Pack(); err != nil {
		return nil, err
	}
	return reply.Data, nil
}

func (q *dnsQuery) refused(reason string) ([]byte, error) {
	q.fail("policy", reason)
	return q.errorResponse(dns.RcodeRefused)
}

// +spec=`Validate the entire response before learning addresses, then return the original wire message including negative-cache records.`
// +link=component://docs/network.md
func (p *policyControl) exchange(ctx context.Context, q *dnsQuery, payload []byte, upstream func() ([]byte, error)) ([]byte, error) {
	query := &dns.Msg{Data: payload}
	if err := query.Unpack(); err != nil {
		q.fail("query", "invalid_query")
		return nil, err
	}
	// Unpack can represent a missing question type or class as zero.
	if query.Response || len(query.Question) != 1 ||
		query.Question[0].Header().Class == 0 || dns.RRToType(query.Question[0]) == 0 {
		q.fail("query", "invalid_query")
		return nil, fmt.Errorf("network: expected one DNS question")
	}
	q.request = query
	name, qtype := dnsutil.Question(query)
	q.name = name
	q.QType = dnsutil.TypeToString(qtype)
	p.mu.Lock()
	revision := p.revision
	available := !p.closed && !p.uncertain
	allowed := available && p.current.domainAction(q.name) == "allow"
	p.mu.Unlock()
	if !available {
		return q.refused("policy_unavailable")
	}
	if !allowed {
		return q.refused("domain_denied")
	}
	data, err := upstream()
	if err != nil {
		return nil, err
	}
	answer := dns.Msg{Data: data}
	if err := answer.Unpack(); err != nil {
		q.fail("response", "invalid_response")
		return nil, err
	}
	if !answer.Response || answer.ID != query.ID || answer.Opcode != query.Opcode ||
		len(answer.Question) != 1 || *answer.Question[0].Header() != *query.Question[0].Header() ||
		dns.RRToType(answer.Question[0]) != qtype {
		q.fail("response", "invalid_response")
		return nil, fmt.Errorf("network: mismatched DNS response")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.uncertain {
		return q.refused("policy_unavailable")
	}
	if p.revision != revision {
		return q.refused("policy_changed")
	}
	// An allowed hostname may use an unlisted CDN alias. Only explicit rules deny it.
	aliases := p.current
	aliases.DefaultAction = "allow"
	var addresses []dnsAddress
	for _, record := range answer.Answer {
		var ip netip.Addr
		switch body := record.(type) {
		case *dns.CNAME:
			if aliases.domainAction(body.Target) == "deny" {
				return q.refused("cname_denied")
			}
			continue
		case *dns.A:
			ip = body.Addr
		case *dns.AAAA:
			ip = body.Addr.Unmap()
		default:
			continue
		}
		if !ip.IsValid() {
			q.fail("response", "invalid_response")
			return nil, fmt.Errorf("network: empty DNS address record")
		}
		if p.current.deniesIP(ip) {
			return q.refused("ip_denied")
		}
		ttl := min(record.Header().TTL, 300)
		if ttl == 0 {
			ttl = 1
		}
		addresses = append(addresses, dnsAddress{IP: ip, TTL: ttl})
	}
	if p.current.DefaultAction == "deny" && len(addresses) > 0 {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		// Publish DNS only after the kernel accepted its bounded, expiring IP set.
		now := time.Now()
		learned := make(map[netip.Addr]time.Time, len(p.learned)+len(addresses))
		for ip, expires := range p.learned {
			if expires.After(now) {
				learned[ip] = expires
			}
		}
		for _, address := range addresses {
			learned[address.IP] = now.Add(time.Duration(address.TTL) * time.Second)
		}
		if len(learned) > 4096 {
			q.fail("learn", "address_limit")
			return nil, fmt.Errorf("network: DNS policy address limit reached")
		}
		entries := make([]dnsAddress, 0, len(learned))
		for ip, expires := range learned {
			entries = append(entries, dnsAddress{IP: ip, TTL: uint32(max(1, expires.Sub(now).Seconds()))})
		}
		if err := p.learn(ctx, entries); err != nil {
			q.fail("learn", "nft_update_failed")
			return nil, err
		}
		p.learned = learned
	}
	q.response(answer.Rcode)
	return data, nil
}
