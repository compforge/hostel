package egress

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	"github.com/qiankunli/hostel/internal/host/network/dns"
)

type DNSAddress struct {
	IP  netip.Addr
	TTL uint32
}

func (p *Controller) CheckQuery(name string) (uint64, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.uncertain {
		return 0, "policy_unavailable"
	}
	if p.current.domainAction(name) != "allow" {
		return 0, "domain_denied"
	}
	return p.revision, ""
}

// +spec=`A response from an older policy revision cannot restore addresses after revocation. Commit grants under the policy lock before publishing the reply.`
// +link=component://docs/network.md
func (p *Controller) CheckAnswer(ctx context.Context, revision uint64, records []dns.Record) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.uncertain {
		return "policy_unavailable", nil
	}
	if p.revision != revision {
		return "policy_changed", nil
	}
	// An allowed hostname may use an unlisted CDN alias. Only explicit rules deny it.
	aliases := p.current
	aliases.DefaultAction = "allow"
	var addresses []DNSAddress
	for _, record := range records {
		if !record.IP.IsValid() {
			if aliases.domainAction(record.CNAME) == "deny" {
				return "cname_denied", nil
			}
			continue
		}
		if p.current.deniesIP(record.IP) {
			return "ip_denied", nil
		}
		addresses = append(addresses, DNSAddress{IP: record.IP, TTL: min(max(record.TTL, 1), 300)})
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
			return "address_limit", fmt.Errorf("network: DNS policy address limit reached")
		}
		entries := make([]DNSAddress, 0, len(learned))
		for ip, expires := range learned {
			entries = append(entries, DNSAddress{IP: ip, TTL: uint32(max(1, expires.Sub(now).Seconds()))})
		}
		if err := p.learn(ctx, entries); err != nil {
			return "nft_update_failed", err
		}
		p.learned = learned
	}
	return "", nil
}
