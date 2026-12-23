//go:build linux

package carrier

import (
	"errors"
	"fmt"
	"strings"

	"github.com/qiankunli/hostel/internal/host/facts"
	"golang.org/x/sys/unix"
)

// +why=`Rule out missing capabilities before recording probe ownership: even rollback of an empty allocation needs nft access.`
func CheckCapabilities(privateNetNS bool) error {
	process, caps := facts.ReadProcessFacts()
	if process.StatusReadError != "" {
		return fmt.Errorf("read effective capabilities: %s", process.StatusReadError)
	}
	if process.Capabilities.Effective == "" {
		return errors.New("CapEff missing from /proc/self/status")
	}
	var missing []string
	if caps&(1<<unix.CAP_NET_ADMIN) == 0 {
		missing = append(missing, "CAP_NET_ADMIN")
	}
	if privateNetNS && caps&(1<<unix.CAP_SYS_ADMIN) == 0 {
		missing = append(missing, "CAP_SYS_ADMIN")
	}
	if len(missing) != 0 {
		return fmt.Errorf("missing effective capabilities: %s", strings.Join(missing, ", "))
	}
	return nil
}
