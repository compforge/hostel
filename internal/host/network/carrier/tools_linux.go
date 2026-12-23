//go:build linux

package carrier

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

func Run(ctx context.Context, input, command string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if len(detail) > 1024 {
			detail = detail[:1024]
		}
		return nil, fmt.Errorf("%s %s: %w: %s", filepath.Base(command), strings.Join(args, " "), err, detail)
	}
	return out, nil
}

// DeleteTables removes the inet and ip tables in one retryable transaction.
func DeleteTables(ctx context.Context, nft, name string) error {
	script := fmt.Sprintf("add table inet %s\ndelete table inet %s\nadd table ip %s\ndelete table ip %s\n", name, name, name, name)
	_, err := Run(ctx, script, nft, "-f", "-")
	return err
}
