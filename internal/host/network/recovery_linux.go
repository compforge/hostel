//go:build linux

package network

import (
	"context"
	"fmt"

	"github.com/qiankunli/hostel/internal/host/network/allocation"
	"github.com/qiankunli/hostel/internal/host/network/netns"
	"github.com/qiankunli/hostel/internal/host/network/uid"
)

// OpenAllocationStore reconciles both backends before either starts admitting work.
func OpenAllocationStore(ctx context.Context, directory string) (*allocation.Store, error) {
	return allocation.Open(ctx, directory, func(ctx context.Context, r allocation.Record) error {
		switch r.Kind {
		case allocation.KindNetNS:
			return netns.Recover(ctx, r)
		case allocation.KindUID:
			return uid.Recover(ctx, r)
		default:
			return fmt.Errorf("unknown network allocation kind %q", r.Kind)
		}
	})
}
