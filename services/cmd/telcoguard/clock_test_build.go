//go:build crashtest

package main

import (
	"os"
	"syscall"
	"time"
)

// commandClock lets the tests of the key commands say what time it is. Only the binary the tests build has this.
func commandClock() time.Time {
	if t, err := time.Parse(time.RFC3339, os.Getenv("TELCOGUARD_TEST_NOW")); err == nil {
		return t
	}
	return time.Now()
}

// recorded kills the process where TELCOGUARD_CRASH_AT says, as a lost answer of the commit would look.
func recorded() {
	if os.Getenv("TELCOGUARD_CRASH_AT") == "keys.recorded" {
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		select {}
	}
}
