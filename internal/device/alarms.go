package device

import (
	"context"
	"regexp"

	"github.com/mattiaswal/koll/internal/restconf"
)

// Alarm is one active alarm on a device, from ietf-alarms. Alarms that
// have cleared are history and are not kept.
type Alarm struct {
	// Severity is critical, major, minor, warning or indeterminate.
	Severity string `json:"severity"`
	// Type is what kind of alarm it is, such as link-down.
	Type string `json:"type"`
	// Resource is what the alarm is about. For an interface it is the
	// interface name. Otherwise it is the path the device gives.
	Resource string `json:"resource,omitempty"`
	Text     string `json:"text,omitempty"`
	// Since is when the alarm was last raised.
	Since string `json:"since,omitempty"`
}

var interfaceResource = regexp.MustCompile(`^/ietf-interfaces:interfaces/interface\[name='([^']+)'\]$`)

// ReadAlarms reads the active alarms of a device, worst first. A device
// without the alarm model has none.
func ReadAlarms(ctx context.Context, c *restconf.Client) ([]Alarm, error) {
	var doc struct {
		Alarms struct {
			List struct {
				Alarm []struct {
					Resource string `json:"resource"`
					Type     string `json:"alarm-type-id"`
					Cleared  bool   `json:"is-cleared"`
					Severity string `json:"perceived-severity"`
					Text     string `json:"alarm-text"`
					Raised   string `json:"last-raised"`
					Created  string `json:"time-created"`
				} `json:"alarm"`
			} `json:"alarm-list"`
		} `json:"ietf-alarms:alarms"`
	}
	if err := c.GetOper(ctx, "ietf-alarms:alarms", &doc); err != nil {
		if restconf.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Alarm
	for _, a := range doc.Alarms.List.Alarm {
		if a.Cleared {
			continue
		}
		al := Alarm{Severity: a.Severity, Type: shortIdentity(a.Type), Resource: a.Resource, Text: a.Text, Since: a.Raised}
		if al.Since == "" {
			al.Since = a.Created
		}
		if m := interfaceResource.FindStringSubmatch(a.Resource); m != nil {
			al.Resource = m[1]
		}
		out = append(out, al)
	}
	// Worst first, and steady within one severity.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && SeverityRank(out[j].Severity) > SeverityRank(out[j-1].Severity); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}

// SeverityRank orders alarm severities, higher is worse.
func SeverityRank(s string) int {
	switch s {
	case "critical":
		return 5
	case "major":
		return 4
	case "minor":
		return 3
	case "warning":
		return 2
	case "indeterminate":
		return 1
	}
	return 0
}
