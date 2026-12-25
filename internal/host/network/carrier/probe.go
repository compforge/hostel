// Package carrier provides network observations and operations on the host namespace.
package carrier

import (
	hostel "github.com/qiankunli/hostel/internal"
)

type Probe struct {
	Err        error             `json:"-"`
	Attempted  bool              `json:"attempted"`
	Stage      string            `json:"stage"`
	DurationMS int64             `json:"duration_ms"`
	Error      string            `json:"error,omitempty"`
	Cause      hostel.ErrorCause `json:"cause,omitempty"`
}
