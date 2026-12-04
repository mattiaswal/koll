//go:build !windows

package window

// installed finds a browser that is not in the path, which here they
// all are.
func installed() string { return "" }
