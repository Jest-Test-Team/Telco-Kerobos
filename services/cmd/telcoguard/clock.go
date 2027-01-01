//go:build !crashtest

package main

import "time"

// commandClock is the time the key commands act at.
func commandClock() time.Time { return time.Now() }

// recorded is a step the crash tests can kill at: the database has a key change, keys.json still lists it.
func recorded() {}
