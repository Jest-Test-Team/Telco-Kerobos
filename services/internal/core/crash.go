//go:build !crashtest

package core

// crashPoint marks a step at which the crash tests kill the process. It does nothing in any build that is run.
func crashPoint(string) {}
