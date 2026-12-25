//go:build !linux

package uid

import (
	"context"

	hostel "github.com/qiankunli/hostel/internal"
	"github.com/qiankunli/hostel/internal/host/network/allocation"
	"github.com/qiankunli/hostel/internal/host/network/carrier"
	"github.com/qiankunli/hostel/internal/host/network/ports"
)

func Probe(context.Context, *ports.Manager, *allocation.Store) (Provider, carrier.Probe) {
	return nil, carrier.Probe{Stage: "platform", Cause: hostel.CauseCarrier, Error: "UID policy requires Linux"}
}
