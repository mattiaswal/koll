package device

import (
	"context"
	"errors"

	"github.com/mattiaswal/koll/internal/restconf"
)

// Software is what a device says about the software it runs and about
// an installation in progress, from infix-system-software.
type Software struct {
	// Compatible is the kind of software the device takes, such as
	// infix-x86_64. Devices with the same value take the same file.
	Compatible string `json:"compatible"`
	// Booted is the slot the device runs from, primary or secondary.
	Booted string `json:"booted,omitempty"`
	// Version is the version in the booted slot.
	Version string `json:"version,omitempty"`
	// BootOrder is the slots in the order they are tried at boot. An
	// installation puts the slot it wrote first.
	BootOrder []string `json:"bootOrder,omitempty"`
	// BootTime is when the device last started. It changes on reboot.
	BootTime  string    `json:"bootTime,omitempty"`
	Installer Installer `json:"installer"`
}

type Installer struct {
	// Operation is idle when nothing is being installed.
	Operation string `json:"operation,omitempty"`
	Percent   int    `json:"percent,omitempty"`
	Message   string `json:"message,omitempty"`
	LastError string `json:"lastError,omitempty"`
}

// ReadSoftware reads the software state. It returns nil without error
// for a device that has no such state.
func ReadSoftware(ctx context.Context, c *restconf.Client) (*Software, error) {
	var st struct {
		State struct {
			Clock struct {
				Boot string `json:"boot-datetime"`
			} `json:"clock"`
			Software *struct {
				Compatible string   `json:"compatible"`
				Booted     string   `json:"booted"`
				BootOrder  []string `json:"boot-order"`
				Installer  struct {
					Operation string `json:"operation"`
					Progress  struct {
						Percentage int    `json:"percentage"`
						Message    string `json:"message"`
					} `json:"progress"`
					LastError string `json:"last-error"`
				} `json:"installer"`
				Slot []struct {
					Name     string `json:"name"`
					Bootname string `json:"bootname"`
					State    string `json:"state"`
					Bundle   struct {
						Version string `json:"version"`
					} `json:"bundle"`
				} `json:"slot"`
			} `json:"infix-system:software"`
		} `json:"ietf-system:system-state"`
	}
	// Only the boot time and the software state are asked for. The
	// whole system state also has the status of every service and more,
	// which a small device takes long to put together. A server that
	// does not know the fields filter is asked for all of it.
	err := c.GetOper(ctx, "ietf-system:system-state?fields=clock/boot-datetime;infix-system:software", &st)
	var refused *restconf.Error
	if errors.As(err, &refused) && !restconf.IsNotFound(err) {
		err = c.GetOper(ctx, "ietf-system:system-state", &st)
	}
	if err != nil {
		if restconf.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	in := st.State.Software
	if in == nil {
		return nil, nil
	}
	sw := &Software{
		Compatible: in.Compatible,
		Booted:     in.Booted,
		BootOrder:  in.BootOrder,
		BootTime:   st.State.Clock.Boot,
		Installer: Installer{
			Operation: in.Installer.Operation,
			Percent:   in.Installer.Progress.Percentage,
			Message:   in.Installer.Progress.Message,
			LastError: in.Installer.LastError,
		},
	}
	for _, s := range in.Slot {
		if s.State == "booted" || (sw.Version == "" && s.Bootname != "" && s.Bootname == in.Booted) {
			sw.Version = s.Bundle.Version
		}
	}
	return sw, nil
}
