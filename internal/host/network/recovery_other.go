//go:build !linux

package network

import (
	"context"

	"github.com/qiankunli/hostel/internal/host/network/allocation"
)

// No persistent network mechanisms are installed on these platforms.
func OpenAllocationStore(context.Context, string) (*allocation.Store, error) { return nil, nil }
