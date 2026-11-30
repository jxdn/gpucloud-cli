package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/spf13/cobra"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
	"k8s.io/streaming/pkg/httpstream"
)

// portSpec is one [LOCAL:]REMOTE argument; local 0 picks a free port.
type portSpec struct{ local, remote int }

func (p portSpec) String() string { return strconv.Itoa(p.local) + ":" + strconv.Itoa(p.remote) }

// parsePortSpec reads 8888 (same local port), 18888:8888 or :8888 (a free
// local port).
func parsePortSpec(s string) (portSpec, error) {
	bad := fmt.Errorf("port %q: want REMOTE, LOCAL:REMOTE or :REMOTE with ports of 1-65535", s)
	num := func(v string, zeroOK bool) (int, bool) {
		n, err := strconv.Atoi(v)
		return n, err == nil && n <= 65535 && (n >= 1 || zeroOK && n == 0)
	}
	l, r, hasLocal := strings.Cut(s, ":")
	if !hasLocal {
		n, ok := num(s, false)
		if !ok {
			return portSpec{}, bad
		}
		return portSpec{n, n}, nil
	}
	remote, ok := num(r, false)
	if !ok {
		return portSpec{}, bad
	}
	local := 0
	if l != "" {
		if local, ok = num(l, true); !ok {
			return portSpec{}, bad
		}
	}
	return portSpec{local, remote}, nil
}

// checkDeclaredPorts fails, listing the declared ports, when a remote port
// isn't one the pod declares: the hub would answer 400.
func checkDeclaredPorts(p api.Pod, specs []portSpec) error {
	declared := map[int]bool{}
	for _, pt := range p.Ports {
		declared[pt.Port] = true
	}
	for _, s := range specs {
		if !declared[s.remote] {
			return fmt.Errorf("pod %s does not declare port %d; its ports: %s (ports are set at create with --port)", p.Name, s.remote, portsText(p.Ports))
		}
	}
	return nil
}

// portForwardURL is the hub's port-forward URL, always with the ports query:
// the hub checks it (SPDY carries the ports in stream headers it doesn't read).
func portForwardURL(base, podID string, specs []portSpec) (*url.URL, error) {
	u, err := url.Parse(base + "/api/v1/pods/" + url.PathEscape(podID) + "/portforward")
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	for _, s := range specs {
		q.Add("ports", strconv.Itoa(s.remote))
	}
	u.RawQuery = q.Encode()
	return u, nil
}

// newPortForwarder forwards through a dialer that tries SPDY-over-WebSocket
// first and falls back to SPDY, as kubectl does. Both honour cfg.Proxy (the
// WebSocket round tripper uses it, else the environment's proxy).
func newPortForwarder(cfg *rest.Config, u *url.URL, addresses, ports []string, stop, ready chan struct{}, out, errOut io.Writer) (*portforward.PortForwarder, error) {
	ws, err := portforward.NewSPDYOverWebsocketDialer(u, cfg)
	if err != nil {
		return nil, err
	}
	rt, upgrader, err := spdy.RoundTripperFor(cfg)
	if err != nil {
		return nil, err
	}
	sp := spdy.NewDialer(upgrader, &http.Client{Transport: rt}, http.MethodPost, u)
	dialer := portforward.NewFallbackDialer(ws, sp, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
	return portforward.NewOnAddresses(dialer, addresses, ports, stop, ready, out, errOut)
}

func (a *app) newPodPortForwardCmd() *cobra.Command {
	var addresses []string
	var showToken bool
	cmd := &cobra.Command{
		Use:   "port-forward <pod> [LOCAL:]REMOTE...",
		Short: "Forward local ports to a running GPU pod's declared ports",
		Example: "  hubctl pod port-forward my-pod 8888 --show-token\n" +
			"  hubctl pod port-forward my-pod 18888:8888 :6006",
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var specs []portSpec
			for _, s := range args[1:] {
				p, err := parsePortSpec(s)
				if err != nil {
					return err
				}
				specs = append(specs, p)
			}
			c, s, err := a.client()
			if err != nil {
				return err
			}
			p, err := resolvePod(cmd.Context(), c, args[0])
			if err != nil {
				return err
			}
			if p.Phase != api.PodRunning {
				return fmt.Errorf("pod %s is %s, not Running: start the pod first: hubctl pod start %s", p.Name, p.Phase, p.Name)
			}
			if err := checkDeclaredPorts(p, specs); err != nil {
				return err
			}
			u, err := portForwardURL(c.base, p.ID, specs)
			if err != nil {
				return err
			}
			proxy, err := proxyFunc(s.conn.proxyURL, s.conn.getenv)
			if err != nil {
				return err
			}
			// With a CA file set, client-go trusts only that CA (rest.Config can't
			// add it to the system pool); the README says so.
			cfg := &rest.Config{Host: c.base, BearerToken: c.token, Proxy: proxy,
				TLSClientConfig: rest.TLSClientConfig{CAFile: s.conn.caFile}}
			ports := make([]string, len(specs))
			for i, sp := range specs {
				ports[i] = sp.String()
			}
			stop, ready := make(chan struct{}), make(chan struct{})
			sig := make(chan os.Signal, 1)
			signal.Notify(sig, os.Interrupt, terminateSignal)
			defer signal.Stop(sig)
			go func() {
				select {
				case <-sig:
				case <-cmd.Context().Done():
				}
				close(stop)
			}()
			out := cmd.OutOrStdout()
			fw, err := newPortForwarder(cfg, u, addresses, ports, stop, ready, out, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			go func() {
				<-ready
				printJupyterURL(out, fw, p, showToken)
			}()
			err = fw.ForwardPorts()
			if err != nil && strings.Contains(err.Error(), "400") {
				return fmt.Errorf("the hub refused the port-forward (%w); the pod's ports: %s", err, portsText(p.Ports))
			}
			return err
		},
	}
	cmd.Flags().StringSliceVar(&addresses, "address", []string{"127.0.0.1"}, "local addresses to listen on (comma-separated)")
	cmd.Flags().BoolVar(&showToken, "show-token", false, "print the Jupyter URL with its token")
	return cmd
}

// printJupyterURL prints the /lab?token= URL once the Jupyter port is
// forwarded, if asked.
func printJupyterURL(w io.Writer, fw *portforward.PortForwarder, p api.Pod, showToken bool) {
	if !showToken {
		return
	}
	if p.JupyterToken == "" {
		printf(w, "Pod %s has no Jupyter token.\n", p.Name)
		return
	}
	got, err := fw.GetPorts()
	if err != nil {
		return
	}
	jp := jupyterPort(p)
	for _, fp := range got {
		if int(fp.Remote) == jp {
			printf(w, "Jupyter: http://localhost:%d/lab?token=%s\n", fp.Local, p.JupyterToken)
			return
		}
	}
}
