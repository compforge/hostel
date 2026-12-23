// Package tool describes the tools a Bed subsystem can select and combine.
// A tool may be an external program, a kernel mechanism, or an identity-based
// technique; the subsystem owns its selection and lifecycle.
package tool

import (
	"fmt"

	"github.com/qiankunli/hostel/protocol"
)

type Policy = protocol.ToolPolicy

const (
	Auto     = protocol.ToolAuto
	Off      = protocol.ToolOff
	Required = protocol.ToolRequired
)

type Requirements = protocol.ToolRequirements
type Status = protocol.ToolStatus

func Describe(p Policy, requirements Requirements, probed, available, selected bool, reason string) Status {
	s := Status{Policy: p.Effective(), Requirements: requirements, Probe: "not_probed", Reason: reason}
	if p.Effective() == Off {
		s.Reason = "disabled_by_config"
		return s
	}
	if probed {
		s.Probe = "unavailable"
		if available {
			s.Probe = "available"
		}
	}
	s.Selected = selected
	return s
}

// CheckRequired is called after subsystem-owned selection, before publishing readiness.
func CheckRequired(name string, s Status) error {
	if s.Policy == Required && !s.Selected {
		reason := s.Reason
		if reason == "" {
			reason = "tool unavailable or excluded by subsystem selection"
		}
		return fmt.Errorf("%s required but not selected: %s", name, reason)
	}
	return nil
}
