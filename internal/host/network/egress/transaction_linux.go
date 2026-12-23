//go:build linux

package egress

import (
	"context"
	"errors"
	"os/exec"
)

// +spec=`A normal nft rejection leaves the old transaction intact; cancellation or a killed process leaves commit acknowledgement uncertain.`
func TransactionError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if ctx.Err() == nil && errors.As(err, &exit) && exit.ProcessState.Exited() {
		return &PolicyUnchangedError{Err: err}
	}
	return err
}
