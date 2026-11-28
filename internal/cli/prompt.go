package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// errNoTerminal is returned when a password prompt is needed but stdin is not
// a terminal (a pipe, CI): use --password-stdin instead.
var errNoTerminal = errors.New("stdin is not a terminal, so hubctl can't prompt for a password: use --password-stdin")

// readPasswordFromTerminal prompts on stderr and reads a password from the
// terminal without echoing it (doc 10 §12).
func readPasswordFromTerminal(prompt string) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", errNoTerminal
	}
	_, _ = fmt.Fprint(os.Stderr, prompt)
	b, err := term.ReadPassword(fd)
	_, _ = fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", fmt.Errorf("read password: %w", err)
	}
	return string(b), nil
}

// lineReader reads newline-terminated lines from stdin, without the newline.
type lineReader struct{ r *bufio.Reader }

func newLineReader(r io.Reader) *lineReader { return &lineReader{r: bufio.NewReader(r)} }

// next returns the next line; a last line without a newline counts.
func (l *lineReader) next(what string) (string, error) {
	s, err := l.r.ReadString('\n')
	if err != nil && (!errors.Is(err, io.EOF) || s == "") {
		if errors.Is(err, io.EOF) {
			return "", fmt.Errorf("read %s from stdin: no input", what)
		}
		return "", fmt.Errorf("read %s from stdin: %w", what, err)
	}
	return strings.TrimRight(s, "\r\n"), nil
}

// readSecret returns a non-empty secret: the next stdin line when fromStdin,
// else from a hidden prompt.
func (a *app) readSecret(lines *lineReader, fromStdin bool, prompt, what string) (string, error) {
	var (
		s   string
		err error
	)
	if fromStdin {
		s, err = lines.next(what)
	} else {
		s, err = a.env.ReadPassword(prompt)
	}
	if err != nil {
		return "", err
	}
	if s == "" {
		return "", fmt.Errorf("%s must not be empty", what)
	}
	return s, nil
}

// promptLine asks for a visible value (a username) on stderr and reads a line.
func promptLine(lines *lineReader, stderr io.Writer, prompt, what string) (string, error) {
	_, _ = fmt.Fprint(stderr, prompt)
	s, err := lines.next(what)
	if err != nil {
		return "", err
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("%s must not be empty", what)
	}
	return s, nil
}
