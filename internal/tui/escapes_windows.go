package tui

import (
	"os"

	"golang.org/x/sys/windows"
)

// escapes makes the console take escape sequences. The old console of
// Windows prints them as they are until it is told to. What it returns
// puts the console back.
func escapes() func() {
	h := windows.Handle(os.Stdout.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) != nil {
		return func() {}
	}
	windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING|windows.ENABLE_PROCESSED_OUTPUT)
	return func() { windows.SetConsoleMode(h, mode) }
}
