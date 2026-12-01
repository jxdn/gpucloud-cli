//go:build windows

package cli

import (
	"errors"
	"io"
	"os/exec"
)

// runSSH runs ssh and returns its exit code (Windows has no exec).
func runSSH(args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	path, err := exec.LookPath("ssh")
	if err != nil {
		return 0, errors.New("ssh is not on PATH: install the OpenSSH Client (Settings > Optional features)")
	}
	cmd := exec.Command(path, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	err = cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	return 0, err
}
