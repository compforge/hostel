package protocol

import "fmt"

type ToolPolicy string

const (
	ToolAuto     ToolPolicy = "auto"
	ToolOff      ToolPolicy = "off"
	ToolRequired ToolPolicy = "required"
)

// Effective gives omitted programmatic configuration the same default as startup.
func (p ToolPolicy) Effective() ToolPolicy {
	if p == "" {
		return ToolAuto
	}
	return p
}

func (p ToolPolicy) Validate() error {
	switch p.Effective() {
	case ToolAuto, ToolOff, ToolRequired:
		return nil
	}
	return fmt.Errorf("invalid tool policy %q: expected auto, off or required", p)
}

// ToolRequirements describe the prerequisites for using a particular tool.
// Declarations are not proof of availability; Probe and Reason retain execution evidence.
type ToolRequirements struct {
	Capabilities []string `json:"capabilities,omitempty"`
	// Tools lists required external programs, not every kind of Bed tool.
	Tools      []string `json:"tools,omitempty"`
	Conditions []string `json:"conditions,omitempty"`
}

type ToolStatus struct {
	Policy       ToolPolicy       `json:"policy"`
	Requirements ToolRequirements `json:"requirements"`
	Probe        string           `json:"probe"` // not_probed / available / unavailable
	Selected     bool             `json:"selected"`
	Reason       string           `json:"reason,omitempty"`
}
