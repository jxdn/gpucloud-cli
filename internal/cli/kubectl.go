package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"

	"github.com/spf13/cobra"
)

func (a *app) newKubectlCmd() *cobra.Command {
	var cluster string
	cmd := &cobra.Command{
		Use:   "kubectl <cluster> -- <kubectl args...>",
		Short: "Run kubectl against a cluster, through the hub",
		Long: "Write a temporary kubeconfig for the cluster (as hubctl kubeconfig does), run\n" +
			"kubectl --kubeconfig <tmp> <args> with your terminal attached, delete the file, and\n" +
			"exit with kubectl's exit code. Put kubectl's arguments after --. kubectl must be on\n" +
			"PATH (or set HUBCTL_KUBECTL to its path).",
		Example: "  hubctl kubectl edge-1 -- get pods -A\n" +
			"  hubctl kubectl --cluster edge-1 -- logs -f deploy/my-app",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			name, kargs, err := splitKubectlArgs(cluster, args, cmd.ArgsLenAtDash())
			if err != nil {
				return err
			}
			kc, err := a.clusterKubeconfig(ctxOf(cmd), name)
			if err != nil {
				return err
			}
			path, err := writeTempKubeconfig(kc)
			if err != nil {
				return err
			}
			defer func() { _ = os.Remove(path) }()

			code, err := a.env.RunKubectl(kubectlArgs(path, kargs), cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if code != 0 {
				return &ExitError{Code: code}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&cluster, "cluster", "", "cluster name or ID (instead of the first argument)")
	return cmd
}

// splitKubectlArgs separates the cluster from kubectl's arguments. dash is
// cobra's ArgsLenAtDash: the number of arguments before "--", or -1.
func splitKubectlArgs(clusterFlag string, args []string, dash int) (cluster string, kubectl []string, err error) {
	before, after := args, []string(nil)
	if dash >= 0 {
		before, after = args[:dash], args[dash:]
	}
	cluster = clusterFlag
	if cluster == "" {
		if len(before) == 0 {
			return "", nil, errors.New("which cluster? usage: hubctl kubectl <cluster> -- <kubectl args...>")
		}
		cluster, before = before[0], before[1:]
	}
	if len(before) > 0 {
		return "", nil, fmt.Errorf("put kubectl's arguments after --, e.g. hubctl kubectl %s -- %s", cluster, before[0])
	}
	if len(after) == 0 {
		return "", nil, errors.New("no kubectl arguments: usage: hubctl kubectl <cluster> -- <kubectl args...>")
	}
	return cluster, after, nil
}

// kubectlArgs is the argument list for kubectl: our kubeconfig first, then
// the user's arguments unchanged.
func kubectlArgs(kubeconfigPath string, userArgs []string) []string {
	return append([]string{"--kubeconfig", kubeconfigPath}, userArgs...)
}

// writeTempKubeconfig writes kc to a new private temp file (CreateTemp uses
// mode 0600) and returns its path.
func writeTempKubeconfig(kc []byte) (string, error) {
	f, err := os.CreateTemp("", "hubctl-kubeconfig-*.json")
	if err != nil {
		return "", fmt.Errorf("create temporary kubeconfig: %w", err)
	}
	if _, err := f.Write(kc); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("write temporary kubeconfig: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("write temporary kubeconfig: %w", err)
	}
	return f.Name(), nil
}

// runKubectl runs the real kubectl with the given stdio and returns its exit
// code. While it runs, hubctl ignores Ctrl-C: the terminal delivers it to
// kubectl too, and hubctl must live on to delete the temp kubeconfig.
func runKubectl(args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	bin := os.Getenv("HUBCTL_KUBECTL")
	if bin == "" {
		bin = "kubectl"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return 0, fmt.Errorf("kubectl not found (%w): install it, or set HUBCTL_KUBECTL to its path", err)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)

	cmd := exec.Command(path, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	err = cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if code := exit.ExitCode(); code > 0 {
			return code, nil
		}
		return 1, nil // killed by a signal
	}
	if err != nil {
		return 0, fmt.Errorf("run kubectl: %w", err)
	}
	return 0, nil
}
