//go:build linux

package netns

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/qiankunli/hostel/internal/host/network/allocation"
	"github.com/qiankunli/hostel/internal/host/network/carrier"
)

// Recover removes only recorded resources. A live process in the named
// namespace must retain its connectivity and enforcement.
func Recover(ctx context.Context, r allocation.Record) error {
	// /run/netns pins named namespaces even when their last process exits.
	if _, err := os.Stat(filepath.Join("/run/netns", r.Name)); err == nil {
		out, err := carrier.Run(ctx, "", "ip", "netns", "pids", r.Name)
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(out)) != "" {
			return fmt.Errorf("namespace %s still has processes: %s", r.Name, out)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := carrier.DeleteTables(ctx, "nft", r.Name); err != nil {
		return err
	}
	// Only exact names from our locked write-ahead records are touched.
	for _, link := range []string{r.Link, r.Peer} {
		// The peer can remain in the carrier if creation stopped before its move.
		out, err := carrier.Run(ctx, "", "ip", "-j", "link", "show")
		if err != nil {
			return err
		}
		var links []struct {
			Ifname string `json:"ifname"`
		}
		if err := json.Unmarshal(out, &links); err != nil {
			return err
		}
		for _, candidate := range links {
			if candidate.Ifname == link {
				if _, err := carrier.Run(ctx, "", "ip", "link", "del", link); err != nil {
					return err
				}
				break
			}
		}
	}
	if _, err := os.Stat(filepath.Join("/run/netns", r.Name)); err == nil {
		if _, err := carrier.Run(ctx, "", "ip", "netns", "del", r.Name); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.RemoveAll(filepath.Join("/etc/netns", r.Name)); err != nil {
		return err
	}
	return nil
}
