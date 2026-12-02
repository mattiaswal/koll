//go:build unix

package window

import (
	"os"
	"strings"
	"syscall"
	"time"
)

var held *os.File

// Single sees to that one tool at a time runs with a window. The first
// gets say, to tell its address with once it serves. One that is
// started while it runs gets the address, to show a window on the
// first and not start again on the same project file.
func Single(file string) (say func(url string), running string, err error) {
	f, err := os.OpenFile(file, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, "", err
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		// Held for as long as this process lives, so the file must
		// not be closed when nothing refers to it any more.
		held = f
		f.Truncate(0)
		return func(url string) { f.WriteAt([]byte(url+"\n"), 0) }, "", nil
	}
	defer f.Close()
	// The other one may have just started and not serve yet.
	for range 50 {
		raw, _ := os.ReadFile(file)
		if url := strings.TrimSpace(string(raw)); url != "" {
			return nil, url, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil, "", os.ErrDeadlineExceeded
}
