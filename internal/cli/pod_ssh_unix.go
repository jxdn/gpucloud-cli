//go:build !windows

package cli

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
)

// runSSH replaces hubctl with ssh (the terminal, signals and exit code are
// then ssh's own). It returns only when ssh cannot be started.
func runSSH(args []string, _ io.Reader, _, _ io.Writer) (int, error) {
	path, err := exec.LookPath("ssh")
	if err != nil {
		return 0, errors.New("ssh is not on PATH: install the OpenSSH client")
	}
	return 0, syscall.Exec(path, append([]string{"ssh"}, args...), os.Environ())
}
