//go:build linux

package netns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"

	hostel "github.com/qiankunli/hostel/internal"
	"github.com/qiankunli/hostel/internal/host/network/carrier"
)

// Allocate only unused connected /30s. Never replace an existing host route.
// 198.18/15 is benchmark space, not an assumed globally free private subnet.
func (b *linuxBackend) allocate(ctx context.Context) (netip.Addr, netip.Addr, error) {
	out, err := carrier.Run(ctx, "", b.ip, "-j", "-4", "route", "show", "table", "all")
	if err != nil {
		return netip.Addr{}, netip.Addr{}, err
	}
	var routes []struct {
		Dst string `json:"dst"`
	}
	if err = json.Unmarshal(out, &routes); err != nil {
		return netip.Addr{}, netip.Addr{}, err
	}
	for n := uint32(0); n < 32768; n++ {
		raw := uint32(198)<<24 | uint32(18)<<16 | n<<2
		bytes := [4]byte{byte(raw >> 24), byte(raw >> 16), byte(raw >> 8), byte(raw)}
		subnet := netip.PrefixFrom(netip.AddrFrom4(bytes), 30)
		busy := false
		for _, route := range routes {
			if route.Dst == "default" || route.Dst == "0.0.0.0/0" {
				continue
			}
			p, e := netip.ParsePrefix(route.Dst)
			if e != nil {
				if addr, e := netip.ParseAddr(route.Dst); e == nil {
					p = netip.PrefixFrom(addr, 32)
				}
			}
			if p.IsValid() && subnet.Overlaps(p) {
				busy = true
				break
			}
		}
		if !busy {
			return subnet.Addr().Next(), subnet.Addr().Next().Next(), nil
		}
	}
	return netip.Addr{}, netip.Addr{}, hostel.WrapError(hostel.ErrLimitExceeded, "network address allocation", hostel.CauseResource, errors.New("no unused /30 network in 198.18.0.0/15"))
}

// Scope every host rule to this veth. Existing CNI/firewall policy remains in
// force; these tables cannot override a drop in another base chain.
// +why=`IPv4 NAT uses the ip family so Linux 4.19 does not need inet NAT (added in 5.2). Keep inet filtering to block IPv6 on the same veth; install both tables in one nft transaction.`
func (e *linuxEndpoint) rules() string {
	return fmt.Sprintf(`table inet %s {
 chain forward { type filter hook forward priority -10; policy accept;
  iifname "%s" meta nfproto ipv6 drop
  oifname "%s" meta nfproto ipv6 drop
  iifname "%s" ip saddr != %s drop
  iifname "%s" ip daddr 198.18.0.0/15 drop
  oifname "%s" ct state established,related accept
  oifname "%s" drop
 }
}
table ip %s {
 chain nat { type nat hook postrouting priority srcnat; policy accept;
  ip saddr %s oifname != "%s" masquerade
 }
}
`, e.name, e.link, e.link, e.link, e.address, e.link, e.link, e.link, e.name, e.address, e.link)
}
