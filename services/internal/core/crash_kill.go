//go:build crashtest

package core

import (
	"os"
	"sync"
	"syscall"
)

var paused sync.Once

// crashPoint stops this process, once, at the step named by TELCOGUARD_PAUSE_AT, as a long pause would, until a
// test continues it. It kills this process, as a power cut would, at the step named by TELCOGUARD_CRASH_AT. Only the
// binary that the crash tests build has this.
func crashPoint(step string) {
	if os.Getenv("TELCOGUARD_PAUSE_AT") == step {
		paused.Do(func() { _ = syscall.Kill(os.Getpid(), syscall.SIGSTOP) })
	}
	if os.Getenv("TELCOGUARD_CRASH_AT") == step {
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		select {}
	}
}
