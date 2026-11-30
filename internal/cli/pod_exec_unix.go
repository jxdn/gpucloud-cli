//go:build !windows

package cli

import (
	"os"
	"os/signal"
	"syscall"
)

const terminateSignal = syscall.SIGTERM

// watchResize calls f on every SIGWINCH until the returned stop is called.
func watchResize(f func()) (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGWINCH)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-ch:
				f()
			case <-done:
				return
			}
		}
	}()
	return func() { signal.Stop(ch); close(done) }
}
