//go:build !crashtest

package main

import "time"

// commandClock is the time the key commands act at.
func commandClock() time.Time { return time.Now() }
