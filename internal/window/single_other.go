//go:build !unix

package window

// Single does nothing here, see the one for unix.
func Single(file string) (say func(url string), running string, err error) {
	return func(string) {}, "", nil
}
