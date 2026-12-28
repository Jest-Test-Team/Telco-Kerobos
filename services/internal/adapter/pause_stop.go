//go:build crashtest

package adapter

import (
	"os"
	"sync"
	"syscall"
)

var paused sync.Once

// pausePoint stops this process, once, at the step named by TELCOGUARD_PAUSE_AT until a test continues it.
func pausePoint(step string) {
	if os.Getenv("TELCOGUARD_PAUSE_AT") == step {
		paused.Do(func() { _ = syscall.Kill(os.Getpid(), syscall.SIGSTOP) })
	}
}
