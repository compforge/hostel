//go:build linux

package netns

import (
	"context"

	"github.com/qiankunli/hostel/internal/host/network/carrier"
	"github.com/qiankunli/hostel/internal/host/network/egress"
)

func (e *linuxEndpoint) Update(ctx context.Context, change egress.PolicyMutation) (egress.Policy, error) {
	return e.policy.Update(ctx, change)
}

func (e *linuxEndpoint) applyPolicy(ctx context.Context, p egress.Policy) error {
	_, err := carrier.Run(ctx, egress.RenderNetNSPolicy(p, e.gateway.String()), e.owner.ip, "netns", "exec", e.name, e.owner.nft, "-f", "-")
	return egress.TransactionError(ctx, err)
}

func (e *linuxEndpoint) learnDNS(ctx context.Context, addresses []egress.DNSAddress) error {
	_, err := carrier.Run(ctx, egress.RenderDNSSet("hostel_policy", addresses), e.owner.ip, "netns", "exec", e.name, e.owner.nft, "-f", "-")
	return err
}
