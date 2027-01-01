//go:build crashtest

package core

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
)

var paused sync.Once

// crashPoint stops this process, once, at the step named by TELCOGUARD_PAUSE_AT, as a long pause would, until a
// test continues it. It kills this process, as a power cut would, at the step named by TELCOGUARD_CRASH_AT. Only the
// binary that the crash tests build has this.
func crashPoint(step string) {
	if os.Getenv("TELCOGUARD_PAUSE_AT") == step {
		paused.Do(stopUntilContinued)
	}
	if os.Getenv("TELCOGUARD_CRASH_AT") == step {
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		select {}
	}
}

// stopUntilContinued stops this process and returns only after it was continued. Kill can return before the stop
// has taken hold, and the caller would run on past the step. Only SIGCONT ends the wait: it is asked for before the
// stop is sent, so it cannot be missed, and it continues a process whether or not anybody listens for it.
func stopUntilContinued() {
	continued := make(chan os.Signal, 1)
	signal.Notify(continued, syscall.SIGCONT)
	defer signal.Stop(continued)
	if err := syscall.Kill(os.Getpid(), syscall.SIGSTOP); err != nil {
		panic(err)
	}
	<-continued
}
