//go:build !linux

package network

import (
	"context"

	hostel "github.com/qiankunli/hostel/internal"
	"github.com/qiankunli/hostel/internal/host/network/ports"
)

func ProbeUIDPolicy(context.Context, *ports.Manager, ...*AllocationStore) (UIDPolicyProvider, Probe) {
	return nil, Probe{Stage: "platform", Cause: hostel.CauseCarrier, Error: "UID policy requires Linux"}
}
