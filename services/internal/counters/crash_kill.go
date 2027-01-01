//go:build crashtest

package counters

import (
	"os"
	"syscall"
)

// crashPoint kills this process, as a power cut would, at the step named by TELCOGUARD_CRASH_AT. Only the binary that
// the crash tests build has this.
func crashPoint(step string) {
	if os.Getenv("TELCOGUARD_CRASH_AT") == step {
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		select {}
	}
}
