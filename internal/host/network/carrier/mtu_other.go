//go:build !linux

package carrier

import (
	"context"
	"fmt"
)

func defaultRoutes(context.Context) ([]byte, error) {
	return nil, fmt.Errorf("default-route MTU discovery requires Linux")
}
