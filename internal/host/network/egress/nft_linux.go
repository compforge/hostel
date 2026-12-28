//go:build linux

package egress

import (
	"fmt"
	"net/netip"
	"strings"
)

// Delete/create is one nft transaction: readers never observe an empty chain.
// Evaluate every outgoing packet so a policy update also revokes existing flows.
func RenderNetNSPolicy(p Policy, gateway string) string {
	var out strings.Builder
	out.WriteString("add table inet hostel_policy\ndelete table inet hostel_policy\ntable inet hostel_policy {\n")
	writeDNSSets(&out, p)
	out.WriteString("chain output { type filter hook output priority 0; policy drop;\noifname lo accept\nct direction reply accept\n")
	fmt.Fprintf(&out, "ip daddr %s udp dport 53 accept\nip daddr %s tcp dport 53 accept\n", gateway, gateway)
	out.WriteString("udp dport 53 drop\ntcp dport 53 drop\n")
	writePolicyRules(&out, p)
	out.WriteString("}\n}\n")
	return out.String()
}

func writeDNSSets(out *strings.Builder, p Policy) {
	if p.DefaultAction == "deny" && p.RequiresDNSPolicy() {
		out.WriteString("set dns4 { type ipv4_addr; flags timeout; size 4096; }\nset dns6 { type ipv6_addr; flags timeout; size 4096; }\n")
	}
}

func writePolicyRules(out *strings.Builder, p Policy) {
	for _, action := range []string{"deny", "allow"} {
		verdict := "drop"
		if action == "allow" {
			verdict = "accept"
		}
		for _, rule := range p.Egress {
			prefix, ok := targetPrefix(rule.Target)
			if !ok || rule.Action != action {
				continue
			}
			family := "ip"
			if prefix.Addr().Is6() {
				family = "ip6"
			}
			fmt.Fprintf(out, "%s daddr %s %s\n", family, prefix.String(), verdict)
		}
	}
	if p.DefaultAction == "deny" && p.RequiresDNSPolicy() {
		out.WriteString("ip daddr @dns4 accept\nip6 daddr @dns6 accept\n")
	}
	if p.DefaultAction == "allow" {
		out.WriteString("accept\n")
	}
}

func RenderDNSSet(table string, addresses []DNSAddress) string {
	var out strings.Builder
	// Flush and refill both sets in one transaction; retain unexpired answers
	// from other names and refresh repeated answers without duplicate-element errors.
	fmt.Fprintf(&out, "flush set inet %s dns4\nflush set inet %s dns6\n", table, table)
	seen := make(map[string]bool, len(addresses))
	for _, address := range addresses {
		ip := address.IP.String()
		if seen[ip] {
			continue
		}
		seen[ip] = true
		set := "dns4"
		if address.IP.Is6() {
			set = "dns6"
		}
		fmt.Fprintf(&out, "add element inet %s %s { %s timeout %ds }\n", table, set, ip, address.TTL)
	}
	return out.String()
}

type UIDDNSRules struct {
	Redirect       netip.AddrPort
	RemoveRedirect bool
	Resolvers      []netip.Addr
}

// +spec=`Only domain filtering needs OUTPUT NAT. Remove the old redirect in the same transaction that replaces its filter and learned addresses.`
// +link=`docs/network.md#共享网络下的-uid-策略`
func RenderUIDPolicy(name string, uid, daemonUID uint32, p Policy, dns UIDDNSRules) string {
	var out strings.Builder
	if dns.Redirect.IsValid() || dns.RemoveRedirect {
		fmt.Fprintf(&out, "add table ip %s\ndelete table ip %s\n", name, name)
	}
	if dns.Redirect.IsValid() {
		fmt.Fprintf(&out, "table ip %s {\nchain dns { type nat hook output priority -110; policy accept;\n", name)
		for _, protocol := range []string{"udp", "tcp"} {
			fmt.Fprintf(&out, "meta skuid %d %s dport 53 dnat to %s\n", uid, protocol, dns.Redirect)
		}
		out.WriteString("}\n}\n")
	}
	fmt.Fprintf(&out, "add table inet %s\ndelete table inet %s\ntable inet %s {\n", name, name, name)
	writeDNSSets(&out, p)
	out.WriteString("chain output { type filter hook output priority 0; policy accept;\n")
	if dns.Redirect.IsValid() {
		// Guard this resolver even when another UID's own policy allows loopback.
		for _, protocol := range []string{"udp", "tcp"} {
			fmt.Fprintf(&out, "ip daddr %s %s dport %d meta skuid != %d meta skuid != %d drop\n", dns.Redirect.Addr(), protocol, dns.Redirect.Port(), uid, daemonUID)
		}
	}
	fmt.Fprintf(&out, "meta skuid %d jump workload\n}\nchain workload {\n", uid)
	// No blanket loopback or established-flow allowance: updates must revoke existing flows.
	out.WriteString("meta nfproto ipv6 drop\nct direction reply accept\n")
	if dns.Redirect.IsValid() {
		for _, protocol := range []string{"udp", "tcp"} {
			fmt.Fprintf(&out, "ip daddr %s %s dport %d accept\n", dns.Redirect.Addr(), protocol, dns.Redirect.Port())
		}
	} else {
		for _, addr := range dns.Resolvers {
			if !p.deniesIP(addr) {
				fmt.Fprintf(&out, "ip daddr %s udp dport 53 accept\nip daddr %s tcp dport 53 accept\n", addr, addr)
			}
		}
	}
	if dns.Redirect.IsValid() || (p.DefaultAction == "deny" && p.HasIPv4Allow()) {
		out.WriteString("udp dport 53 drop\ntcp dport 53 drop\n")
	}
	writePolicyRules(&out, p)
	out.WriteString("drop\n}\n}\n")
	return out.String()
}
