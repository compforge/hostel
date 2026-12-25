//go:build linux

package uid

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/qiankunli/hostel/internal/host/network/allocation"
	"github.com/qiankunli/hostel/internal/host/network/carrier"
)

// Recover retains enforcement while any non-zombie process holds this UID.
// PID reuse alone is not evidence of ownership.
func Recover(ctx context.Context, r allocation.Record) error {
	paths, err := filepath.Glob("/proc/[0-9]*/status")
	if err != nil {
		return err
	}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		zombie := false
		owned := false
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "State:") {
				f := strings.Fields(line)
				zombie = len(f) > 1 && f[1] == "Z"
			}
			if strings.HasPrefix(line, "Uid:") {
				for _, u := range strings.Fields(line)[1:] {
					if u == strconv.FormatUint(uint64(r.UID), 10) {
						owned = true
					}
				}
			}
		}
		if owned && !zombie {
			return fmt.Errorf("UID %d still has a live process (%s); enforcement retained", r.UID, path)
		}
	}
	return carrier.DeleteTables(ctx, "nft", r.Name)
}
