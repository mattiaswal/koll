//go:build !windows

package tui

// escapes makes the terminal take escape sequences, which here it
// always does. What it returns puts the terminal back.
func escapes() func() { return func() {} }
