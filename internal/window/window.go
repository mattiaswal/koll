// Package window shows the UI in a window of its own, so that the tool
// can be run as a program on the desktop and not as a server with a
// page in the user's browser.
//
// The window is that of a browser of the Chromium kind, started in its
// app mode: no tabs, no address bar, and a profile apart from the one
// the user browses with. That needs nothing built in and nothing
// installed that most desktops do not already have. A web view linked
// into the binary would need a C compiler and WebKitGTK to build, and
// its library to run.
package window

import (
	"errors"
	"os"
	"os/exec"
)

// browsers is what to look for, the first that is installed is used.
var browsers = []string{
	"chromium", "chromium-browser", "google-chrome", "google-chrome-stable",
	"brave-browser", "microsoft-edge", "microsoft-edge-stable", "vivaldi",
}

// Find gives the browser to show the window with. want is the one the
// user asked for, empty for any that is installed.
func Find(want string) (string, error) {
	if want != "" {
		return exec.LookPath(want)
	}
	for _, b := range browsers {
		if p, err := exec.LookPath(b); err == nil {
			return p, nil
		}
	}
	if p := installed(); p != "" {
		return p, nil
	}
	return "", errors.New("no browser of the Chromium kind is installed, the window needs one of Chromium, Chrome, Brave, Edge or Vivaldi. Name another with -browser, or run with -noui and open the address in any browser, or with -tui for the UI in the terminal")
}

// Open shows url in a window and returns the process that has it. The
// process ends when the window is closed, unless a window with the
// same profile is open already. Then the url is handed to that one and
// the process ends at once.
//
// The window is a private one. The login to the devices is typed into
// it, and a private window does not offer to remember passwords and
// leaves nothing of the page on disk when it is closed.
func Open(browser, url, profile string) (*exec.Cmd, error) {
	cmd := exec.Command(browser,
		"--app="+url,
		"--user-data-dir="+profile,
		"--incognito",
		"--class=koll",
		"--no-first-run",
		"--no-default-browser-check",
		"--window-size=1400,900",
	)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}
