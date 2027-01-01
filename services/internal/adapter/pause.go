//go:build !crashtest

package adapter

// pausePoint marks a step at which the crash tests stop the process. It does nothing in any build that is run.
func pausePoint(string) {}
