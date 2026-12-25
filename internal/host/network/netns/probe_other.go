//go:build !linux

package netns

import (
	"context"

	hostel "github.com/qiankunli/hostel/internal"
	"github.com/qiankunli/hostel/internal/host/network/allocation"
	"github.com/qiankunli/hostel/internal/host/network/carrier"
	"github.com/qiankunli/hostel/internal/host/network/ports"
)

func Probe(context.Context, *allocation.Store, int, int, *ports.Manager) (Backend, carrier.Probe) {
	err := hostel.WrapError(hostel.ErrUnavailable, "per-allocation network namespaces require Linux", hostel.CauseCarrier, nil)
	return nil, carrier.Probe{Err: err, Cause: hostel.CauseCarrier, Stage: "platform", Error: err.Error()}
}
