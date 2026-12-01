package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/spf13/cobra"
	"k8s.io/client-go/rest"
)

// SSH into GPU pods (spec 13 §10.4). The hub runs dropbear on api.SSHPort
// in every pod when it has HUB_POD_TOOLS_IMAGE. hubctl puts the user's
// public key in the pod with a piped exec (the hub stores no keys), and ssh
// reaches the server through "hubctl pod ssh-proxy", a port-forward on
// stdin/stdout. The pod's host key lives on its disk, so known_hosts
// entries (under HostKeyAlias hubctl-<podId>) survive restarts.

// defaultSSHKeys are tried in order when no -i is given.
var defaultSSHKeys = []string{"id_ed25519", "id_ecdsa", "id_rsa"}

var (
	sshKeyTypeRe = regexp.MustCompile(`^(ssh-ed25519|ssh-rsa|ecdsa-sha2-nistp(256|384|521)|sk-ssh-ed25519@openssh\.com|sk-ecdsa-sha2-nistp256@openssh\.com)$`)
	sshKeyBlobRe = regexp.MustCompile(`^[A-Za-z0-9+/]+={0,2}$`)
)

// maxSSHKeyBlob bounds the base64 key (an RSA-16384 key is about 2.8 KB).
const maxSSHKeyBlob = 8 << 10

// sshKey is a local key pair: the private key path for ssh -i ("" = ssh's
// own choice) and the authorized_keys line made from the public key.
type sshKey struct {
	identity, pubPath, line string
}

// findSSHKey reads identity+".pub" (identity may name the .pub file itself)
// or, without identity, the first of ~/.ssh/id_{ed25519,ecdsa,rsa}.pub.
func findSSHKey(home, identity string) (sshKey, error) {
	var tries []sshKey
	switch {
	case identity != "" && strings.HasSuffix(identity, ".pub"):
		tries = []sshKey{{identity: strings.TrimSuffix(identity, ".pub"), pubPath: identity}}
	case identity != "":
		tries = []sshKey{{identity: identity, pubPath: identity + ".pub"}}
	default:
		for _, n := range defaultSSHKeys {
			tries = append(tries, sshKey{pubPath: filepath.Join(home, ".ssh", n+".pub")})
		}
	}
	for _, k := range tries {
		b, err := os.ReadFile(k.pubPath)
		if errors.Is(err, os.ErrNotExist) && identity == "" {
			continue
		}
		if err != nil {
			return sshKey{}, fmt.Errorf("cannot read the public key: %w", err)
		}
		line, err := authorizedKeyLine(b)
		if err != nil {
			return sshKey{}, fmt.Errorf("%s: %w", k.pubPath, err)
		}
		k.line = line
		return k, nil
	}
	return sshKey{}, fmt.Errorf("no SSH key in %s: make one with ssh-keygen -t ed25519, or give -i <private key>",
		filepath.Join(home, ".ssh"))
}

// authorizedKeyLine checks an OpenSSH public key file and returns its
// "<type> <base64> hubctl" line. The comment is dropped and both fields are
// checked against strict patterns, so the line is safe in a shell script.
func authorizedKeyLine(b []byte) (string, error) {
	f := strings.Fields(string(b))
	switch {
	case len(f) < 2:
		return "", errors.New("not an OpenSSH public key (want e.g. ssh-ed25519 AAAA...)")
	case !sshKeyTypeRe.MatchString(f[0]):
		return "", fmt.Errorf("unsupported key type %q", truncateText(f[0], 40))
	case len(f[1]) > maxSSHKeyBlob || !sshKeyBlobRe.MatchString(f[1]):
		return "", errors.New("the key is not valid base64")
	}
	return f[0] + " " + f[1] + " hubctl", nil
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// sshPushScript is fed to the pod's shell on stdin: it adds line to the
// SSH keys (once) and starts dropbear again if it is not running. Exit 3:
// the pod has no SSH server.
func sshPushScript(line string) string {
	return `B=/hub/bin/busybox
[ -x "$B" ] && [ -x /hub/bin/dropbear ] || { echo "hubctl: no SSH server in this pod" >&2; exit 3; }
umask 077
$B mkdir -p /hub/ssh/u && $B chmod 700 /hub/ssh/u || exit 4
f=/hub/ssh/u/authorized_keys
k='` + line + `'
$B grep -qxF "$k" "$f" 2>/dev/null || printf '%s\n' "$k" >> "$f" || exit 4
pid=$($B cat /hub/ssh/dropbear.pid 2>/dev/null)
{ [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; } || $B sh /hub/bin/start-sshd
exit 0
`
}

// pushSSHKey adds the key to the pod through a piped exec. The shell's
// output is shown only when it fails.
func pushSSHKey(ctx context.Context, c *Client, p api.Pod, key sshKey, stderr io.Writer) error {
	var out bytes.Buffer
	err := runExec(ctx, c, p, strings.NewReader(sshPushScript(key.line)), &out, &out)
	var exit *ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exit) && exit.Code == 3:
		return fmt.Errorf("pod %s has no SSH server: the hub needs HUB_POD_TOOLS_IMAGE (ask the admin); "+
			"pods running before it was set restart once to get it", p.Name)
	case errors.As(err, &exit):
		_, _ = stderr.Write(out.Bytes())
		return fmt.Errorf("could not add the SSH key to pod %s (exit status %d)", p.Name, exit.Code)
	}
	return err
}

// sshUser is --user, else the template's user ("" for custom images).
func sshUser(ctx context.Context, c *Client, p api.Pod, flag string) (string, error) {
	if flag != "" {
		return flag, nil
	}
	tpls, err := listTemplates(ctx, c)
	if err != nil {
		return "", err
	}
	if i := slices.IndexFunc(tpls, func(t api.PodTemplate) bool { return t.ID == p.Template }); i >= 0 && tpls[i].User != "" {
		return tpls[i].User, nil
	}
	return "", fmt.Errorf("the login user of pod %s's image is not known: give it with --user (e.g. root)", p.Name)
}

// sshAlias is the host name hubctl gives ssh for a pod: HostKeyAlias and
// the Host in ssh-config. The pod ID keeps known_hosts entries apart.
func sshAlias(p api.Pod) string { return "hubctl-" + p.ID }

// proxyCommand is ssh's ProxyCommand for the pod: this hubctl, the hub
// settings (never the token: the saved login or HUB_TOKEN applies), and
// ssh-proxy with an optional public key to push first.
func (a *app) proxyCommand(c *Client, s *settings, p api.Pod, pubPath string) (string, error) {
	exe, err := a.env.executable()
	if err != nil {
		return "", fmt.Errorf("cannot find the hubctl executable: %w", err)
	}
	argv := []string{exe, "--hub", c.base}
	if s.conn.caFile != "" {
		argv = append(argv, "--ca-file", s.conn.caFile)
	}
	if s.conn.proxyURL != "" {
		argv = append(argv, "--proxy-url", s.conn.proxyURL)
	}
	argv = append(argv, "pod", "ssh-proxy", p.ID)
	if pubPath != "" {
		argv = append(argv, "--key", pubPath)
	}
	q := make([]string, len(argv))
	for i, v := range argv {
		q[i] = shellQuote(v, runtime.GOOS == "windows")
	}
	// ssh expands %-tokens in ProxyCommand.
	return strings.ReplaceAll(strings.Join(q, " "), "%", "%%"), nil
}

// shellQuote quotes v for ssh's ProxyCommand: POSIX single quotes (ssh runs
// it with /bin/sh), or on Windows double quotes when needed.
func shellQuote(v string, windows bool) string {
	if v != "" && !strings.ContainsAny(v, " \t\n'\"\\$`!*?[]{}()<>|&;#~=%") {
		return v
	}
	if windows {
		return `"` + strings.ReplaceAll(v, `"`, `\"`) + `"`
	}
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

// sshConfigQuote quotes a value for ssh_config, which knows double quotes only.
func sshConfigQuote(v string) string {
	if strings.ContainsAny(v, " \t\"") {
		return `"` + strings.ReplaceAll(v, `"`, "") + `"`
	}
	return v
}

// runningPod resolves arg and requires it to be Running.
func runningPod(ctx context.Context, c *Client, arg string) (api.Pod, error) {
	p, err := resolvePod(ctx, c, arg)
	if err != nil {
		return p, err
	}
	if p.Phase != api.PodRunning {
		return p, fmt.Errorf("pod %s is %s, not Running: start the pod first: hubctl pod start %s", p.Name, p.Phase, p.Name)
	}
	return p, nil
}

func (a *app) newPodSSHCmd() *cobra.Command {
	var identity, user string
	cmd := &cobra.Command{
		Use:   "ssh <pod> [-- ssh arguments]",
		Short: "SSH into a running GPU pod (for scp, rsync and VS Code too, see ssh-config)",
		Long: "Adds your public key (-i, else ~/.ssh/id_ed25519.pub, id_ecdsa.pub or id_rsa.pub) to the pod\n" +
			"and runs ssh through the hub (no inbound ports). Arguments after -- go to ssh after the host:\n" +
			"a remote command, or ssh options. Needs the OpenSSH client (ssh) on PATH. The pod's host key\n" +
			"is kept on its disk and checked under the name hubctl-<podId>.",
		Example: "  hubctl pod ssh my-pod\n" +
			"  hubctl pod ssh my-pod -i ~/.ssh/work_ed25519 -- nvidia-smi\n" +
			"  hubctl pod ssh my-pod -- -L 6006:localhost:6006",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if n := cmd.ArgsLenAtDash(); n > 1 || (n < 0 && len(args) > 1) {
				return errors.New("give one pod; put ssh arguments after --: hubctl pod ssh <pod> -- <args>")
			}
			home, err := a.env.homeDir()
			if err != nil && identity == "" {
				return err
			}
			key, err := findSSHKey(home, identity)
			if err != nil {
				return err
			}
			c, s, err := a.client()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			p, err := runningPod(ctx, c, args[0])
			if err != nil {
				return err
			}
			if user, err = sshUser(ctx, c, p, user); err != nil {
				return err
			}
			if err := pushSSHKey(ctx, c, p, key, cmd.ErrOrStderr()); err != nil {
				return err
			}
			pc, err := a.proxyCommand(c, s, p, "")
			if err != nil {
				return err
			}
			sshArgs := []string{"-o", "ProxyCommand=" + pc, "-o", "HostKeyAlias=" + sshAlias(p), "-l", user}
			if key.identity != "" {
				sshArgs = append(sshArgs, "-i", key.identity, "-o", "IdentitiesOnly=yes")
			}
			sshArgs = append(append(sshArgs, sshAlias(p)), args[1:]...)
			code, err := a.env.RunSSH(sshArgs, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if code != 0 {
				return &ExitError{Code: code}
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&identity, "identity", "i", "", "private key file; its .pub is added to the pod (default: ~/.ssh/id_ed25519, id_ecdsa or id_rsa)")
	cmd.Flags().StringVar(&user, "user", "", "login user (default: the template's, e.g. jovyan for Jupyter, root for the others)")
	return cmd
}

func (a *app) newPodSSHConfigCmd() *cobra.Command {
	var identity, user string
	cmd := &cobra.Command{
		Use:   "ssh-config <pod>",
		Short: "Print an ~/.ssh/config Host block for a GPU pod (VS Code Remote-SSH, scp, rsync)",
		Long: "Prints a Host block named hubctl-<pod name>. Append it to ~/.ssh/config, then use\n" +
			"ssh hubctl-<pod name>, or pick that host in VS Code Remote-SSH. The ProxyCommand adds your\n" +
			"public key to the pod on each connection, so it works again after a pod restart.",
		Example: "  hubctl pod ssh-config my-pod >> ~/.ssh/config",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			home, err := a.env.homeDir()
			if err != nil && identity == "" {
				return err
			}
			key, err := findSSHKey(home, identity)
			if err != nil {
				return err
			}
			c, s, err := a.client()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			p, err := resolvePod(ctx, c, args[0])
			if err != nil {
				return err
			}
			if user, err = sshUser(ctx, c, p, user); err != nil {
				return err
			}
			pc, err := a.proxyCommand(c, s, p, key.pubPath)
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			printf(w, "# GPU pod %s (%s) through the hub %s, written by hubctl pod ssh-config.\n", p.Name, p.ID, c.base)
			printf(w, "# The pod must be running. hubctl must stay logged in to this hub.\n")
			printf(w, "Host hubctl-%s\n", p.Name)
			printf(w, "  HostName %s\n", sshAlias(p))
			printf(w, "  User %s\n", user)
			printf(w, "  HostKeyAlias %s\n", sshAlias(p))
			printf(w, "  ProxyCommand %s\n", pc)
			if key.identity != "" {
				printf(w, "  IdentityFile %s\n  IdentitiesOnly yes\n", sshConfigQuote(key.identity))
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&identity, "identity", "i", "", "private key file; its .pub is added to the pod (default: ~/.ssh/id_ed25519, id_ecdsa or id_rsa)")
	cmd.Flags().StringVar(&user, "user", "", "login user (default: the template's)")
	return cmd
}

func (a *app) newPodSSHProxyCmd() *cobra.Command {
	var pubPath string
	cmd := &cobra.Command{
		Use:   "ssh-proxy <pod>",
		Short: "Connect stdin and stdout to a pod's SSH server (ssh's ProxyCommand; see ssh-config)",
		Long: "Forwards the pod's SSH port (2222) through the hub and copies it to stdin and stdout, for\n" +
			"ssh's ProxyCommand. With --key, first adds that public key to the pod. Messages go to stderr.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var key sshKey
			if pubPath != "" {
				b, err := os.ReadFile(pubPath)
				if err != nil {
					return fmt.Errorf("cannot read the public key: %w", err)
				}
				if key.line, err = authorizedKeyLine(b); err != nil {
					return fmt.Errorf("%s: %w", pubPath, err)
				}
			}
			c, s, err := a.client()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			p, err := runningPod(ctx, c, args[0])
			if err != nil {
				return err
			}
			if key.line != "" {
				if err := pushSSHKey(ctx, c, p, key, cmd.ErrOrStderr()); err != nil {
					return err
				}
			}
			cfg, err := restConfig(c, s)
			if err != nil {
				return err
			}
			u, err := portForwardURL(c.base, p.ID, []portSpec{{remote: api.SSHPort}})
			if err != nil {
				return err
			}
			return sshProxy(ctx, cfg, u, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	cmd.Flags().StringVar(&pubPath, "key", "", "public key file to add to the pod first")
	return cmd
}

// restConfig is client-go's config for the hub: its URL, token, proxy and,
// when set, CA file (client-go then trusts only that CA).
func restConfig(c *Client, s *settings) (*rest.Config, error) {
	proxy, err := proxyFunc(s.conn.proxyURL, s.conn.getenv)
	if err != nil {
		return nil, err
	}
	return &rest.Config{Host: c.base, BearerToken: c.token, Proxy: proxy,
		TLSClientConfig: rest.TLSClientConfig{CAFile: s.conn.caFile}}, nil
}

// sshProxy forwards a free local port to the pod's SSH port and copies it
// to stdin and stdout until either side closes. stdout carries only the SSH
// stream: client-go's messages go to stderr or nowhere.
func sshProxy(ctx context.Context, cfg *rest.Config, u *url.URL, stdin io.Reader, stdout, stderr io.Writer) error {
	stop, ready := make(chan struct{}), make(chan struct{})
	var once sync.Once
	halt := func() { once.Do(func() { close(stop) }) }
	defer halt()
	fw, err := newPortForwarder(cfg, u, []string{"127.0.0.1"}, []string{"0:" + strconv.Itoa(api.SSHPort)}, stop, ready, io.Discard, stderr)
	if err != nil {
		return err
	}
	errc := make(chan error, 1)
	go func() { errc <- fw.ForwardPorts() }()
	select {
	case err := <-errc:
		// client-go passes on the hub's 400 message ("... is not a declared port ...").
		if err != nil && (strings.Contains(err.Error(), "declared") || strings.Contains(err.Error(), "400")) {
			return fmt.Errorf("the hub refused port %d: SSH is not enabled on this hub (HUB_POD_TOOLS_IMAGE): %w", api.SSHPort, err)
		}
		if err == nil {
			err = errors.New("the port-forward ended")
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-ready:
	}
	got, err := fw.GetPorts()
	if err != nil || len(got) != 1 {
		return fmt.Errorf("the port-forward has no local port: %w", err)
	}
	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(got[0].Local))))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	go func() {
		_, _ = io.Copy(conn, stdin)
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	_, err = io.Copy(stdout, conn)
	return err
}
