//go:build crashtest

package main

import (
	"os"
	"time"
)

// commandClock lets the tests of the key commands say what time it is. Only the binary the tests build has this.
func commandClock() time.Time {
	if t, err := time.Parse(time.RFC3339, os.Getenv("TELCOGUARD_TEST_NOW")); err == nil {
		return t
	}
	return time.Now()
}
