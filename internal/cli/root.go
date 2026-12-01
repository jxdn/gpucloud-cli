// Package cli implements the hubctl commands.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jxdn/gpucloud-api/version"
)

// DefaultHub is the hub URL when neither --hub, HUB_URL nor a saved login
// says otherwise: the local dev gateway (doc 11 §2.5).
const DefaultHub = "https://localhost:8443"

// errNotLoggedIn is returned by every command that needs a token when none
// is found (doc 10 §12).
var errNotLoggedIn = errors.New("not logged in: run hubctl login")

// Env is everything hubctl takes from its surroundings, so tests can replace it.
type Env struct {
	Getenv func(string) string
	// ConfigPath overrides the config file location (default: defaultConfigPath).
	ConfigPath string
	// ReadPassword prompts on stderr and reads a line without echo.
	ReadPassword func(prompt string) (string, error)
	Hostname     func() (string, error)
	// RunKubectl runs kubectl with args and the given stdio, returning its exit code.
	RunKubectl func(args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
	// PollInterval is how often --wait polls the hub.
	PollInterval time.Duration
	// RunSSH runs the OpenSSH client (ssh on PATH) with args, returning its
	// exit code. On Unix it replaces hubctl and returns only on an error.
	RunSSH func(args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
	// Executable is this hubctl's path (default os.Executable), for ssh's ProxyCommand.
	Executable func() (string, error)
	// HomeDir is the user's home (default os.UserHomeDir), for ~/.ssh.
	HomeDir func() (string, error)
}

func (e *Env) executable() (string, error) {
	if e.Executable != nil {
		return e.Executable()
	}
	return os.Executable()
}

func (e *Env) homeDir() (string, error) {
	if e.HomeDir != nil {
		return e.HomeDir()
	}
	return os.UserHomeDir()
}

// DefaultEnv is the real environment.
func DefaultEnv() *Env {
	return &Env{
		Getenv:       os.Getenv,
		ReadPassword: readPasswordFromTerminal,
		Hostname:     os.Hostname,
		RunKubectl:   runKubectl,
		RunSSH:       runSSH,
		PollInterval: 2 * time.Second,
	}
}

// ExitError carries a child process's exit code (hubctl kubectl) to Main.
type ExitError struct{ Code int }

func (e *ExitError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }

// Main runs hubctl with args and returns the process exit code.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return run(DefaultEnv(), args, stdin, stdout, stderr)
}

func run(env *Env, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	root := newRootCmd(env)
	root.SetArgs(args)
	root.SetIn(stdin)
	root.SetOut(stdout)
	root.SetErr(stderr)
	err := root.Execute()
	var exit *ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		return exit.Code
	default:
		_, _ = fmt.Fprintln(stderr, "Error:", err)
		return 1
	}
}

// app holds the global flags and the environment for one hubctl run.
type app struct {
	env      *Env
	hub      string
	caFile   string
	proxyURL string
	token    string
	output   string
}

// NewRootCmd builds the hubctl command tree with the real environment.
func NewRootCmd() *cobra.Command { return newRootCmd(DefaultEnv()) }

func newRootCmd(env *Env) *cobra.Command {
	a := &app{env: env}
	root := &cobra.Command{
		Use:   "hubctl",
		Short: "Command-line client for NUS-IT GPU Cloud",
		Long: "hubctl manages clusters, inference endpoints, users and API tokens on an\n" +
			"NUS-IT GPU Cloud hub, and gives you kubectl access to connected clusters through the hub.\n\n" +
			"Start with: hubctl login --hub https://<hub> [--ca-file ca.pem]",
		SilenceUsage:  true,
		SilenceErrors: true, // Main prints errors, and not kubectl's exit status
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if a.output == "csv" && cmd.Name() == "usage" { // hubctl usage and hubctl billing usage
				return nil
			}
			if a.output != "table" && a.output != "json" {
				return fmt.Errorf("--output must be table or json (csv also for usage and billing usage), not %q", a.output)
			}
			return nil
		},
	}
	f := root.PersistentFlags()
	f.StringVar(&a.hub, "hub", "", "hub URL (env HUB_URL; default: the saved login, else "+DefaultHub+")")
	f.StringVar(&a.caFile, "ca-file", "", "PEM CA certificate to trust for the hub, for private CAs (env HUB_CA_FILE; saved by login)")
	f.StringVar(&a.proxyURL, "proxy-url", "", "proxy for reaching the hub, e.g. socks5://127.0.0.1:1080 (saved by login; else HTTPS_PROXY / ALL_PROXY)")
	f.StringVar(&a.token, "token", "", "API token to use instead of the saved one (prefer env HUB_TOKEN: flags show up in shell history)")
	f.StringVarP(&a.output, "output", "o", "table", "output format: table or json; usage and billing usage also take csv")

	root.AddCommand(
		newVersionCmd(),
		a.newLoginCmd(),
		a.newLogoutCmd(),
		a.newWhoamiCmd(),
		a.newTokenCmd(),
		a.newUserCmd(),
		a.newClusterCmd(),
		a.newRuntimeCmd(),
		a.newInferenceCmd(),
		a.newPodCmd(),
		a.newUsageCmd(),
		a.newBillingCmd(),
		a.newKubeconfigCmd(),
		a.newKubectlCmd(),
	)
	return root
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the hubctl version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "hubctl", version.String())
			return err
		},
	}
}

// settings is the resolved hub, connection and credentials for a command.
type settings struct {
	cfgPath string
	cfg     Config // the saved login, possibly empty
	conn    connection
	token   string
	// savedHub is true when conn.hub is the hub of the saved login, so the
	// saved CA, proxy and token apply.
	savedHub bool
}

// resolve works out the settings. Precedence: flag > environment > saved
// login > default. The saved CA, proxy and token are used only for the saved
// hub, so pointing --hub elsewhere never sends the saved token there.
func (a *app) resolve() (*settings, error) {
	path := a.env.ConfigPath
	if path == "" {
		p, err := defaultConfigPath(a.env.Getenv)
		if err != nil {
			return nil, err
		}
		path = p
	}
	cfg, err := loadConfig(path)
	if err != nil {
		return nil, err
	}
	s := &settings{cfgPath: path, cfg: cfg}

	hub, err := normaliseHubURL(firstNonEmpty(a.hub, a.env.Getenv("HUB_URL"), cfg.Hub, DefaultHub))
	if err != nil {
		return nil, err
	}
	s.savedHub = cfg.Hub != "" && cfg.Hub == hub

	var savedCA, savedProxy, savedToken string
	if s.savedHub {
		savedCA, savedProxy, savedToken = cfg.CAFile, cfg.ProxyURL, cfg.Token
	}
	caFile := firstNonEmpty(a.caFile, a.env.Getenv("HUB_CA_FILE"), savedCA)
	if caFile != "" {
		if caFile, err = filepath.Abs(caFile); err != nil {
			return nil, fmt.Errorf("resolve --ca-file: %w", err)
		}
	}
	s.conn = connection{
		hub:      hub,
		caFile:   caFile,
		proxyURL: firstNonEmpty(a.proxyURL, savedProxy),
		getenv:   a.env.Getenv,
	}
	s.token = firstNonEmpty(a.token, a.env.Getenv("HUB_TOKEN"), savedToken)
	return s, nil
}

// client resolves the settings and returns a client with the API token, or
// errNotLoggedIn when there is none.
func (a *app) client() (*Client, *settings, error) {
	s, err := a.resolve()
	if err != nil {
		return nil, nil, err
	}
	if s.token == "" {
		return nil, nil, errNotLoggedIn
	}
	c, err := s.conn.newClient(s.token)
	if err != nil {
		return nil, nil, err
	}
	return c, s, nil
}

// normaliseHubURL checks that u is an https URL without credentials, query or
// fragment, and drops a trailing slash. Plain http is refused: HTTPS
// everywhere (doc 11 §2.5).
func normaliseHubURL(u string) (string, error) {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" {
		return "", fmt.Errorf("invalid hub URL %q: want e.g. %s", u, DefaultHub)
	}
	if p.Scheme != "https" {
		return "", fmt.Errorf("invalid hub URL %q: the hub must be reached over https://", u)
	}
	if p.User != nil || p.RawQuery != "" || p.Fragment != "" {
		return "", fmt.Errorf("invalid hub URL %q: no user, query or fragment allowed", u)
	}
	return strings.TrimRight(p.Scheme+"://"+p.Host+p.EscapedPath(), "/"), nil
}

// hubOrigin is scheme://host[:port] of the hub URL: what the hub expects in
// the Origin header of session requests (doc 10 §6).
func hubOrigin(hub string) string {
	p, err := url.Parse(hub)
	if err != nil {
		return hub
	}
	return p.Scheme + "://" + p.Host
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// ctxOf returns the command's context, or Background when there is none.
func ctxOf(cmd *cobra.Command) context.Context {
	if c := cmd.Context(); c != nil {
		return c
	}
	return context.Background()
}
