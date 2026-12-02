package server

import "time"

// Streaming says whether a device has a notification stream open.
func (s *Server) Streaming(id string) bool { return s.streaming(id) }

// Seq is the number the pages are told when something has changed.
func (s *Server) Seq() int {
	seq, _ := s.feed.now()
	return seq
}

// The waits of the watcher are made short for the fake devices. For the
// whole test run and not per test: watchers of a test that has ended
// can still be on their way out when the next one starts.
func init() {
	watchSettle, watchRetry, watchRetryMax = 20*time.Millisecond, 50*time.Millisecond, 200*time.Millisecond
}
