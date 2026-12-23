//go:build linux

package egress

import (
	"context"
	"errors"
	"os/exec"
	"testing"
)

func TestPolicyTransactionFailureEvidence(t *testing.T) {
	rejected := exec.Command("sh", "-c", "exit 1").Run()
	killed := exec.Command("sh", "-c", "kill -KILL $$").Run()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name      string
		ctx       context.Context
		err       error
		unchanged bool
	}{
		{"normal rejection", t.Context(), rejected, true},
		{"killed", t.Context(), killed, false},
		{"canceled", canceled, rejected, false},
		{"unknown error", t.Context(), errors.New("lost acknowledgement"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := TransactionError(tc.ctx, tc.err)
			var unchanged *PolicyUnchangedError
			if errors.As(result, &unchanged) != tc.unchanged || !errors.Is(result, tc.err) {
				t.Fatalf("failure classification: %v", result)
			}
		})
	}
}
