package window

import (
	"os"
	"path/filepath"
)

// installed finds a browser where Windows has them. They are not in
// the path there. Edge comes with Windows, so there is always one.
func installed() string {
	var roots []string
	for _, v := range []string{"ProgramFiles", "ProgramFiles(x86)", "LocalAppData"} {
		if d := os.Getenv(v); d != "" {
			roots = append(roots, d)
		}
	}
	for _, exe := range []string{
		`Chromium\Application\chrome.exe`,
		`Google\Chrome\Application\chrome.exe`,
		`BraveSoftware\Brave-Browser\Application\brave.exe`,
		`Microsoft\Edge\Application\msedge.exe`,
		`Vivaldi\Application\vivaldi.exe`,
	} {
		for _, r := range roots {
			p := filepath.Join(r, exe)
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	return ""
}
