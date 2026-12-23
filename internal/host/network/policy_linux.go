//go:build linux

package network

import (
	"context"
	"errors"
	"os/exec"

	"github.com/qiankunli/hostel/internal/host/network/egress"
)

func (e *linuxEndpoint) Policy() *egress.Controller { return e.policy }
func (e *linuxEndpoint) applyPolicy(ctx context.Context, p egress.Policy) error {
	_, err := run(ctx, egress.RenderNetNSPolicy(p, e.gateway.String()), e.owner.ip, "netns", "exec", e.name, e.owner.nft, "-f", "-")
	return policyTransactionError(ctx, err)
}

// +spec=`A normal nft rejection leaves the old transaction intact; cancellation or a killed process leaves commit acknowledgement uncertain.`
func policyTransactionError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if ctx.Err() == nil && errors.As(err, &exit) && exit.ProcessState.Exited() {
		return &egress.PolicyUnchangedError{Err: err}
	}
	return err
}

func (e *linuxEndpoint) learnDNS(ctx context.Context, addresses []egress.DNSAddress) error {
	_, err := run(ctx, egress.RenderDNSSet("hostel_policy", addresses), e.owner.ip, "netns", "exec", e.name, e.owner.nft, "-f", "-")
	return err
}
