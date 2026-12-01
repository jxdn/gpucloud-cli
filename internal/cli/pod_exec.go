package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"

	"github.com/coder/websocket"
	"github.com/jxdn/gpucloud-api/api"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// execControl is a text frame of the hub's terminal protocol (spec 09 §10).
type execControl struct {
	Type string `json:"type"`
	Pod  string `json:"pod,omitempty"`
	Cols int    `json:"cols,omitempty"`
	Rows int    `json:"rows,omitempty"`
}

func (a *app) newPodExecCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "exec <pod>",
		Short: "Open a terminal (login shell) in a running GPU pod",
		Long: "Open an interactive login shell (bash, else sh) in the pod's container through the hub.\n" +
			"Running a given command (hubctl pod exec <pod> -- cmd) is not supported yet.",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 1 {
				return errors.New("give one pod: hubctl pod exec <pod> (running a given command is not supported yet; the hub opens a login shell)")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			p, err := resolvePod(cmd.Context(), c, args[0])
			if err != nil {
				return err
			}
			return runExec(cmd.Context(), c, p, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
}

// execURL is the WebSocket URL of a pod's terminal. Without a local
// terminal (piped input) it asks for an exec without a TTY (spec 13 §10).
func execURL(base, podID string, tty bool) string {
	u := base + "/api/v1/pods/" + url.PathEscape(podID) + "/exec"
	if !tty {
		u += "?tty=false"
	}
	return u
}

// execDialError makes a failed upgrade readable from the hub's JSON answer.
func execDialError(c *Client, p api.Pod, resp *http.Response, err error) error {
	if resp == nil {
		return transportError(c.base, err)
	}
	he := decodeHubError(resp)
	switch {
	case isHubCode(he, api.CodePodNotRunning) || isHubStatus(he, http.StatusConflict):
		return fmt.Errorf("pod %s is not running: start the pod first: hubctl pod start %s", p.Name, p.Name)
	case isHubCode(he, api.CodeTooManySessions):
		wait := ""
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			wait = " in " + ra + " seconds"
		}
		return fmt.Errorf("the hub's limit of open pod terminals is reached: close one, or try again%s", wait)
	case isHubStatus(he, http.StatusServiceUnavailable):
		return fmt.Errorf("the pod's cluster is offline or busy, try again later (%w)", he)
	}
	return podError(he)
}

func runExec(ctx context.Context, c *Client, p api.Pod, stdin io.Reader, stdout, stderr io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	hc := *c.http
	hc.Timeout = 0
	hdr := http.Header{}
	if c.token != "" {
		hdr.Set("Authorization", "Bearer "+c.token)
	}
	tty := isTerminal(stdin)
	conn, resp, err := websocket.Dial(ctx, execURL(c.base, p.ID, tty), &websocket.DialOptions{HTTPClient: &hc, HTTPHeader: hdr})
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		return execDialError(c, p, resp, err)
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(1 << 20)

	// Wait for ready before touching the terminal.
	for {
		typ, b, err := conn.Read(ctx)
		if err != nil {
			return execClosed(err, stderr)
		}
		if typ == websocket.MessageBinary {
			_, _ = stdout.Write(b)
			continue
		}
		var m execControl
		if json.Unmarshal(b, &m) == nil && m.Type == "ready" {
			break
		}
	}

	if tty {
		fd := int(stdin.(*os.File).Fd())
		old, err := term.MakeRaw(fd)
		if err != nil {
			return fmt.Errorf("cannot put the terminal in raw mode: %w", err)
		}
		defer func() { _ = term.Restore(fd, old) }()
		sendResize := func() {
			cols, rows, err := term.GetSize(fd)
			if err != nil {
				return
			}
			b, _ := json.Marshal(execControl{Type: "resize", Cols: cols, Rows: rows})
			_ = conn.Write(ctx, websocket.MessageText, b)
		}
		sendResize()
		stopWinch := watchResize(sendResize)
		defer stopWinch()
		// Raw mode turns Ctrl-C into a byte for the remote shell; a SIGTERM
		// still ends the session with the terminal restored.
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, terminateSignal)
		defer signal.Stop(sig)
		go func() {
			select {
			case <-sig:
				cancel()
			case <-ctx.Done():
			}
		}()
	}

	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := stdin.Read(buf)
			if n > 0 {
				if conn.Write(ctx, websocket.MessageBinary, buf[:n]) != nil {
					return
				}
			}
			if err != nil {
				if !tty && errors.Is(err, io.EOF) {
					// End of piped input: the hub closes the shell's stdin
					// and relays its output until it exits.
					b, _ := json.Marshal(execControl{Type: "stdin_eof"})
					_ = conn.Write(ctx, websocket.MessageText, b)
				}
				return
			}
		}
	}()

	for {
		typ, b, err := conn.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				_ = conn.Close(websocket.StatusNormalClosure, "")
				return nil
			}
			return execClosed(err, stderr)
		}
		if typ == websocket.MessageBinary {
			if _, err := stdout.Write(b); err != nil {
				return err
			}
		} // other control frames are ignored
	}
}

// exitReasonPrefix starts the hub's normal-close reason when the shell
// exited: "process exited with code N".
const exitReasonPrefix = "process exited with code "

// execClosed maps the hub's close, as kubectl exec does: a normal close
// exits with the shell's code from the reason ("process exited with code N",
// out-of-range codes become 1), else 0; anything else prints the reason and
// exits 1.
func execClosed(err error, stderr io.Writer) error {
	var ce websocket.CloseError
	if errors.As(err, &ce) {
		if ce.Code == websocket.StatusNormalClosure {
			num, ok := strings.CutPrefix(strings.TrimSpace(ce.Reason), exitReasonPrefix)
			n, convErr := strconv.Atoi(num)
			switch {
			case !ok || convErr != nil || n == 0:
				return nil
			case n < 0 || n > 255:
				return &ExitError{Code: 1}
			}
			return &ExitError{Code: n}
		}
		reason := strings.TrimSpace(ce.Reason)
		if reason == "" {
			reason = fmt.Sprintf("closed with status %d", ce.Code)
		}
		printf(stderr, "\r\n%s\r\n", reason)
		return &ExitError{Code: 1} // the reason is already printed
	}
	return fmt.Errorf("terminal connection lost: %w", err)
}
