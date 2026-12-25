//go:build linux

package carrier

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"strings"
)

func ReadResolvers() ([]string, string, error) {
	data, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return nil, "", err
	}
	var resolvers []string
	var options strings.Builder
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) >= 2 && fields[0] == "nameserver" {
			if ip, err := netip.ParseAddr(fields[1]); err == nil {
				resolvers = append(resolvers, net.JoinHostPort(ip.String(), "53"))
			}
		} else if fields[0] == "search" || fields[0] == "domain" || fields[0] == "options" {
			options.WriteString(line + "\n")
		}
	}
	if len(resolvers) == 0 {
		return nil, "", errors.New("no nameservers in /etc/resolv.conf")
	}
	return resolvers, options.String(), nil
}
