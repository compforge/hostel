//go:build linux

package carrier

import (
	"context"
)

func defaultRoutes(ctx context.Context) ([]byte, error) {
	return Run(ctx, "", "ip", "-j", "-4", "route", "show", "table", "all", "default")
}
