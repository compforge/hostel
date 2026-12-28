//go:build linux

package egress

import (
	"net/netip"
	"strings"
	"testing"
)

func TestPolicyRulesDenyBeforeAllow(t *testing.T) {
	p := Policy{DefaultAction: "allow", Egress: []Rule{{Action: "allow", Target: "10.0.0.0/8"}, {Action: "deny", Target: "10.2.0.0/16"}}}
	rules := RenderNetNSPolicy(p, "198.18.0.1")
	if strings.Index(rules, "10.2.0.0/16 drop") > strings.Index(rules, "10.0.0.0/8 accept") || strings.Contains(rules, "ct state established") {
		t.Fatal(rules)
	}
}

func TestUIDRulesScopeDNSAndDoNotBypassPolicy(t *testing.T) {
	p := Policy{DefaultAction: "deny", Egress: []Rule{
		{Action: "allow", Target: "10.0.0.0/8"},
		{Action: "deny", Target: "10.1.0.0/16"},
		{Action: "allow", Target: "*.test"},
	}}
	rules := RenderUIDPolicy("owned", 200001, 0, p, UIDDNSRules{Redirect: netip.MustParseAddrPort("127.0.0.1:40531")})
	for _, want := range []string{"meta skuid 200001 jump workload", "meta skuid 200001 udp dport 53 dnat to 127.0.0.1:40531", "meta skuid != 200001 meta skuid != 0 drop", "meta nfproto ipv6 drop"} {
		if !strings.Contains(rules, want) {
			t.Fatalf("missing %q in %s", want, rules)
		}
	}
	if strings.Contains(rules, "oifname lo accept") || strings.Contains(rules, "ct state established") || strings.Index(rules, "10.1.0.0/16 drop") > strings.Index(rules, "10.0.0.0/8 accept") {
		t.Fatal(rules)
	}
}
