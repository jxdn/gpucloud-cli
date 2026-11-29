package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"

	"github.com/spf13/cobra"

	"github.com/jxdn/gpucloud-api/api"
)

// The kubeconfig is written as JSON with encoding/json: kubectl reads JSON
// kubeconfigs (JSON is YAML), and it avoids a YAML dependency and any
// hand-rolled quoting.

type kubeconfig struct {
	APIVersion     string             `json:"apiVersion"`
	Kind           string             `json:"kind"`
	Clusters       []namedKubeCluster `json:"clusters"`
	Users          []namedKubeUser    `json:"users"`
	Contexts       []namedKubeContext `json:"contexts"`
	CurrentContext string             `json:"current-context"`
}

type namedKubeCluster struct {
	Name    string      `json:"name"`
	Cluster kubeCluster `json:"cluster"`
}

type kubeCluster struct {
	Server                   string `json:"server"`
	CertificateAuthorityData []byte `json:"certificate-authority-data,omitempty"` // base64 in JSON, as kubectl expects
	ProxyURL                 string `json:"proxy-url,omitempty"`
}

type namedKubeUser struct {
	Name string   `json:"name"`
	User kubeUser `json:"user"`
}

type kubeUser struct {
	Token string `json:"token"`
}

type namedKubeContext struct {
	Name    string      `json:"name"`
	Context kubeContext `json:"context"`
}

type kubeContext struct {
	Cluster   string `json:"cluster"`
	User      string `json:"user"`
	Namespace string `json:"namespace,omitempty"`
}

// workloadsNamespace is the default namespace of every hub context: operators
// and viewers are only bound there (doc 10 §9.3), and inference runs there.
const workloadsNamespace = "hub-workloads"

// kubeconfigParams is what a kubeconfig for one cluster through the hub needs.
type kubeconfigParams struct {
	Hub         string // hub URL without a trailing slash
	ClusterID   string
	ClusterName string
	Token       string
	CAData      []byte // PEM; empty when the hub has a public certificate
	ProxyURL    string // e.g. socks5://127.0.0.1:1080; kubectl supports it natively
}

// kubeconfigUser is the kubeconfig user name (doc 10 §12).
const kubeconfigUser = "hub"

// buildKubeconfig returns a kubeconfig whose server is {hub}/k8s/{id}
// (spec 09 §7.3), authenticating with the API token (doc 10 §12), trusting
// the hub's CA and using its proxy when set (doc 11 §2.5).
func buildKubeconfig(p kubeconfigParams) ([]byte, error) {
	if p.Token == "" {
		return nil, errNotLoggedIn
	}
	kc := kubeconfig{
		APIVersion: "v1",
		Kind:       "Config",
		Clusters: []namedKubeCluster{{Name: p.ClusterName, Cluster: kubeCluster{
			Server:                   p.Hub + "/k8s/" + p.ClusterID,
			CertificateAuthorityData: p.CAData,
			ProxyURL:                 p.ProxyURL,
		}}},
		Users:          []namedKubeUser{{Name: kubeconfigUser, User: kubeUser{Token: p.Token}}},
		Contexts:       []namedKubeContext{{Name: p.ClusterName, Context: kubeContext{Cluster: p.ClusterName, User: kubeconfigUser, Namespace: workloadsNamespace}}},
		CurrentContext: p.ClusterName,
	}
	b, err := json.MarshalIndent(kc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode kubeconfig: %w", err)
	}
	return append(b, '\n'), nil
}

// clusterKubeconfig resolves the cluster and builds its kubeconfig with the
// current settings: the token by --token > HUB_TOKEN > saved login.
func (a *app) clusterKubeconfig(ctx context.Context, cluster string) ([]byte, error) {
	c, s, err := a.client()
	if err != nil {
		return nil, err
	}
	cl, err := resolveCluster(ctx, c, cluster)
	if isHubStatus(err, http.StatusForbidden) && hasNoKubectl(ctx, c) {
		return nil, errNoKubectl
	}
	if err != nil {
		return nil, err
	}
	var ca []byte
	if s.conn.caFile != "" {
		if ca, err = os.ReadFile(s.conn.caFile); err != nil {
			return nil, fmt.Errorf("read --ca-file: %w", err)
		}
	}
	return buildKubeconfig(kubeconfigParams{
		Hub: s.conn.hub, ClusterID: cl.ID, ClusterName: cl.Name,
		Token: s.token, CAData: ca, ProxyURL: s.conn.proxyURL,
	})
}

// errNoKubectl is hubctl kubeconfig's and hubctl kubectl's answer to a user,
// whose role has no kubectl through the hub (doc 10 §2).
var errNoKubectl = errors.New("your role (user) has no kubectl access through the hub; " +
	"ask an administrator for the viewer, operator or admin role if you need it")

// hasNoKubectl reports whether the signed-in user's role has no kubectl
// (api.KubeGroupForRole is empty). Asked only after the hub refused the
// cluster list, so other roles pay no extra request.
func hasNoKubectl(ctx context.Context, c *Client) bool {
	var me api.User
	return c.get(ctx, "/api/v1/auth/me", &me) == nil && api.KubeGroupForRole(me.Role) == ""
}

func (a *app) newKubeconfigCmd() *cobra.Command {
	var cluster string
	cmd := &cobra.Command{
		Use:   "kubeconfig <cluster> | --cluster <name|id>",
		Short: "Print a kubeconfig for a cluster, through the hub",
		Long: "Print a kubeconfig (JSON, which kubectl reads like YAML) for a cluster. Its server is\n" +
			"{hub}/k8s/{clusterId}; it holds your API token (or --token), the hub's CA from\n" +
			"--ca-file and the --proxy-url. Treat the output as a secret. The user role has no\n" +
			"kubectl through the hub.",
		Example: "  hubctl kubeconfig edge-1 > edge-1.kubeconfig && chmod 600 edge-1.kubeconfig\n" +
			"  KUBECONFIG=edge-1.kubeconfig kubectl get nodes",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := clusterArg(cluster, args)
			if err != nil {
				return err
			}
			b, err := a.clusterKubeconfig(ctxOf(cmd), name)
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(b)
			return err
		},
	}
	cmd.Flags().StringVar(&cluster, "cluster", "", "cluster name or ID")
	return cmd
}

// clusterArg takes the cluster from --cluster or the one positional argument.
func clusterArg(flag string, args []string) (string, error) {
	switch {
	case flag != "" && len(args) > 0:
		return "", errors.New("give the cluster either as an argument or with --cluster, not both")
	case flag != "":
		return flag, nil
	case len(args) == 1:
		return args[0], nil
	}
	return "", errors.New("which cluster? give its name or ID, or --cluster")
}
