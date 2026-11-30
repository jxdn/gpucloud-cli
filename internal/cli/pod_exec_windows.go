//go:build windows

package cli

import "syscall"

const terminateSignal = syscall.SIGTERM

// watchResize: Windows has no SIGWINCH; the size sent at start stays.
func watchResize(func()) (stop func()) { return func() {} }
