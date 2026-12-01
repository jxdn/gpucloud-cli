package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jxdn/gpucloud-api/api"
)

// defaultDeployTimeout is how long inference deploy --wait waits (spec 09 §11.1).
const defaultDeployTimeout = 30 * time.Minute

func (a *app) newInferenceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "inference",
		Aliases: []string{"inf"},
		Short:   "Deploy and manage inference endpoints",
		Long: "Deploy model servers to connected clusters and get their OpenAI-compatible URLs.\n\n" +
			"Endpoints are addressed by ID (ep-...) or as <cluster>/<name>, where <cluster> is a\n" +
			"cluster name or ID.",
	}
	cmd.AddCommand(
		a.newInferenceDeployCmd(),
		a.newInferenceListCmd(),
		a.newInferenceGetCmd(),
		a.newInferenceDeleteCmd(),
		a.newInferenceURLCmd(),
		a.newExternalCmd(),
	)
	return cmd
}

func (a *app) newInferenceDeployCmd() *cobra.Command {
	var (
		cluster, runtime, model, cpu, memory string
		gpus, replicas                       int
		extraArgs, envs                      []string
		wait                                 bool
		timeout                              time.Duration
	)
	cmd := &cobra.Command{
		Use:   "deploy <name> --cluster <c> --runtime <r> --model <m>",
		Short: "Deploy an inference endpoint (operator)",
		Long: "Deploy a model server on a cluster. The name is also the model name clients send.\n" +
			"See hubctl runtime list for the runtimes and an example model for each.\n\n" +
			"Example:\n" +
			"  hubctl inference deploy qwen-small --cluster edge-1 --runtime llamacpp \\\n" +
			"    --model Qwen/Qwen2.5-0.5B-Instruct-GGUF:qwen2.5-0.5b-instruct-q4_k_m.gguf --wait",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			env, err := parseEnvFlags(envs)
			if err != nil {
				return err
			}
			req := api.CreateInferenceRequest{
				Name: args[0], Runtime: runtime, Model: model,
				CPU: cpu, Memory: memory, ExtraArgs: extraArgs, Env: env,
			}
			if cmd.Flags().Changed("gpus") {
				req.GPUs = &gpus
			}
			if cmd.Flags().Changed("replicas") {
				req.Replicas = &replicas
			}

			c, _, err := a.client()
			if err != nil {
				return err
			}
			ctx := ctxOf(cmd)
			cl, err := resolveCluster(ctx, c, cluster)
			if err != nil {
				return err
			}
			req.ClusterID = cl.ID
			// Check locally first so every mistake shows at once; the hub
			// validates again and is the authority.
			rts, err := listRuntimes(ctx, c)
			if err != nil {
				return err
			}
			if err := req.Validate(rts); err != nil {
				return fmt.Errorf("invalid inference endpoint: %w", err)
			}

			var ep api.InferenceEndpoint
			if err := c.post(ctx, "/api/v1/inference", req, &ep); err != nil {
				return err
			}
			if !wait {
				if a.output == "json" {
					return printJSON(cmd.OutOrStdout(), ep)
				}
				printDeployed(cmd.OutOrStdout(), ep)
				printf(cmd.OutOrStdout(), "Follow it with: hubctl inference get %s/%s\n", ep.ClusterName, ep.Name)
				return nil
			}
			if a.output != "json" {
				printDeployed(cmd.OutOrStdout(), ep)
			}
			final, err := a.waitReady(ctx, cmd.ErrOrStderr(), c, ep, timeout)
			if a.output == "json" && (final.Phase == api.PhaseReady || final.Phase == api.PhaseFailed) {
				if perr := printJSON(cmd.OutOrStdout(), final); perr != nil && err == nil {
					err = perr
				}
			} else if err == nil {
				printf(cmd.OutOrStdout(), "Inference endpoint %s is Ready: %s\n", final.Name, final.URL)
			}
			return err
		},
	}
	f := cmd.Flags()
	f.StringVar(&cluster, "cluster", "", "cluster name or ID to deploy to (required)")
	f.StringVar(&runtime, "runtime", "", "runtime ID, see hubctl runtime list (required)")
	f.StringVar(&model, "model", "", "model to serve, in the runtime's format (required)")
	f.IntVar(&gpus, "gpus", 0, "GPUs per replica (default: the runtime's default)")
	f.IntVar(&replicas, "replicas", 1, "number of replicas")
	f.StringVar(&cpu, "cpu", "", "CPU request per replica, e.g. 4 or 500m (default: the runtime's default)")
	f.StringVar(&memory, "memory", "", "memory request per replica, e.g. 16Gi (default: the runtime's default)")
	f.StringArrayVar(&extraArgs, "arg", nil, "extra argument for the model server, repeatable (e.g. --arg=--max-model-len=8192)")
	f.StringArrayVar(&envs, "env", nil, "environment variable KEY=VALUE for the model server, repeatable")
	f.BoolVar(&wait, "wait", false, "wait until the endpoint is Ready (exit 1 if it fails or times out)")
	f.DurationVar(&timeout, "timeout", defaultDeployTimeout, "how long --wait waits")
	for _, name := range []string{"cluster", "runtime", "model"} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}

// parseEnvFlags turns repeated --env KEY=VALUE flags into a map. Only the
// first '=' splits, so values may contain '='. Errors never echo a value,
// which may be a secret. Key syntax is left to api.CreateInferenceRequest.Validate.
func parseEnvFlags(flags []string) (map[string]string, error) {
	if len(flags) == 0 {
		return nil, nil
	}
	env := make(map[string]string, len(flags))
	for _, f := range flags {
		k, v, ok := strings.Cut(f, "=")
		switch {
		case !ok:
			return nil, fmt.Errorf("--env %q: want KEY=VALUE", f)
		case k == "":
			return nil, errors.New("--env with an empty name: want KEY=VALUE")
		}
		if _, dup := env[k]; dup {
			return nil, fmt.Errorf("--env %s is given more than once", k)
		}
		env[k] = v
	}
	return env, nil
}

func printDeployed(w io.Writer, ep api.InferenceEndpoint) {
	printf(w, "Inference endpoint %s created on cluster %s (id %s, phase %s).\n", ep.Name, ep.ClusterName, ep.ID, ep.Phase)
	printf(w, "URL: %s\n", ep.URL)
}

// waitReady polls the endpoint until it is Ready, Failed or gone, or timeout
// passes, printing phase changes to w. It returns the last state it saw.
// Hub 5xx answers and connection errors are retried: a 30-minute wait should
// survive a gateway restart.
func (a *app) waitReady(ctx context.Context, w io.Writer, c *Client, ep api.InferenceEndpoint, timeout time.Duration) (api.InferenceEndpoint, error) {
	printf(w, "Waiting up to %s for %s to be Ready...\n", timeout, ep.Name)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	interval := a.env.PollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()

	last := ep
	var lastLine string
	for {
		cur, err := getEndpoint(ctx, c, ep.ID)
		switch {
		case err != nil && ctx.Err() != nil:
			// The timeout hit during the request: report it below.
		case err != nil:
			var he *HubError
			if errors.As(err, &he) && he.Status < http.StatusInternalServerError {
				if he.Status == http.StatusNotFound {
					return last, fmt.Errorf("inference endpoint %s was deleted while waiting", ep.Name)
				}
				return last, err
			}
			printf(w, "  hub not answering, retrying: %v\n", err)
		default:
			last = cur
			if line := phaseLine(cur); line != lastLine {
				printf(w, "  %s\n", line)
				lastLine = line
			}
			switch cur.Phase {
			case api.PhaseReady:
				return cur, nil
			case api.PhaseFailed:
				return cur, fmt.Errorf("inference endpoint %s failed: %s (see hubctl inference get %s/%s)",
					cur.Name, dash(cur.Message), cur.ClusterName, cur.Name)
			case api.PhaseDeleting:
				return cur, fmt.Errorf("inference endpoint %s is being deleted", cur.Name)
			}
		}
		select {
		case <-ctx.Done():
			return last, fmt.Errorf("inference endpoint %s is not Ready after %s (phase %s); it keeps deploying: "+
				"check it with hubctl inference get %s/%s", ep.Name, timeout, last.Phase, last.ClusterName, last.Name)
		case <-tick.C:
		}
	}
}

func phaseLine(ep api.InferenceEndpoint) string {
	s := fmt.Sprintf("%s, %d/%d replicas ready", ep.Phase, ep.ReadyReplicas, ep.Replicas)
	if ep.Message != "" {
		s += ": " + ep.Message
	}
	return s
}

func getEndpoint(ctx context.Context, c *Client, id string) (api.InferenceEndpoint, error) {
	var ep api.InferenceEndpoint
	err := c.get(ctx, "/api/v1/inference/"+url.PathEscape(id), &ep)
	return ep, err
}

// resolveEndpoint finds an endpoint by ID or by <cluster>/<name>, where
// <cluster> is a cluster name or ID resolved through the clusters list. A
// name may also belong to an endpoint still being deleted; the live one wins.
func resolveEndpoint(ctx context.Context, c *Client, arg string) (api.InferenceEndpoint, error) {
	clusterArg, name, byName := strings.Cut(arg, "/")
	if !byName {
		ep, err := getEndpoint(ctx, c, arg)
		if isHubStatus(err, http.StatusNotFound) {
			return ep, fmt.Errorf("no inference endpoint with ID %q: address endpoints by ID or as <cluster>/<name> "+
				"(see hubctl inference list)", arg)
		}
		return ep, err
	}
	if clusterArg == "" || name == "" || strings.Contains(name, "/") {
		return api.InferenceEndpoint{}, fmt.Errorf("invalid endpoint %q: want an ID or <cluster>/<name>", arg)
	}
	cl, err := resolveCluster(ctx, c, clusterArg)
	if isHubStatus(err, http.StatusForbidden) {
		return api.InferenceEndpoint{}, fmt.Errorf("%w\nyour role can't see clusters: address the endpoint by ID (see hubctl inference list)", err)
	}
	if err != nil {
		return api.InferenceEndpoint{}, err
	}
	eps, err := listEndpoints(ctx, c, cl.ID)
	if err != nil {
		return api.InferenceEndpoint{}, err
	}
	var deleting *api.InferenceEndpoint
	for i, ep := range eps {
		if ep.Name != name {
			continue
		}
		if ep.Phase != api.PhaseDeleting {
			return ep, nil
		}
		deleting = &eps[i]
	}
	if deleting != nil {
		return *deleting, nil
	}
	return api.InferenceEndpoint{}, fmt.Errorf("no inference endpoint named %q on cluster %s (see hubctl inference list --cluster %s)",
		name, cl.Name, cl.Name)
}

// isSummary reports whether ep came as an api.InferenceEndpointSummary,
// what the hub gives the user role (doc 10 §2): it has no cluster.
func isSummary(ep api.InferenceEndpoint) bool { return ep.ClusterID == "" }

// endpointJSON is what -o json prints for ep: the summary when that is all
// the hub sent, so no empty cluster or runtime fields appear.
func endpointJSON(ep api.InferenceEndpoint) any {
	if isSummary(ep) {
		return ep.Summary()
	}
	return ep
}

// listEndpoints lists the endpoints of one cluster, or of all when clusterID is empty.
func listEndpoints(ctx context.Context, c *Client, clusterID string) ([]api.InferenceEndpoint, error) {
	path := "/api/v1/inference"
	if clusterID != "" {
		path += "?clusterId=" + url.QueryEscape(clusterID)
	}
	var eps []api.InferenceEndpoint
	if err := c.get(ctx, path, &eps); err != nil {
		return nil, err
	}
	return eps, nil
}

func (a *app) newInferenceListCmd() *cobra.Command {
	var cluster string
	cmd := &cobra.Command{
		Use:   "list [--cluster <c>]",
		Short: "List inference endpoints, including those being deleted",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			ctx := ctxOf(cmd)
			var clusterID string
			if cluster != "" {
				cl, err := resolveCluster(ctx, c, cluster)
				if isHubStatus(err, http.StatusForbidden) {
					return fmt.Errorf("%w\nyour role can't see clusters: run hubctl inference list without --cluster", err)
				}
				if err != nil {
					return err
				}
				clusterID = cl.ID
			}
			eps, err := listEndpoints(ctx, c, clusterID)
			if err != nil {
				return err
			}
			if len(eps) > 0 && isSummary(eps[0]) {
				return a.printEndpointSummaries(cmd.OutOrStdout(), eps)
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), eps)
			}
			t := newTable(cmd.OutOrStdout(), "CLUSTER", "NAME", "ID", "RUNTIME", "PHASE", "READY", "GPUS", "MODEL", "CREATED")
			for _, ep := range eps {
				t.row(ep.ClusterName, ep.Name, ep.ID, ep.Runtime, string(ep.Phase), readyOf(ep),
					strconv.Itoa(ep.GPUs), ep.Model, fmtTime(ep.CreatedAt))
			}
			return t.flush()
		},
	}
	cmd.Flags().StringVar(&cluster, "cluster", "", "only endpoints on this cluster (name or ID)")
	return cmd
}

// printEndpointSummaries prints the user role's endpoint list (doc 10 §2):
// what is needed to call an endpoint, nothing about clusters.
func (a *app) printEndpointSummaries(w io.Writer, eps []api.InferenceEndpoint) error {
	if a.output == "json" {
		out := make([]api.InferenceEndpointSummary, len(eps))
		for i, ep := range eps {
			out[i] = ep.Summary()
		}
		return printJSON(w, out)
	}
	t := newTable(w, "NAME", "ID", "PHASE", "MODEL", "URL")
	for _, ep := range eps {
		t.row(ep.Name, ep.ID, string(ep.Phase), ep.Model, ep.URL)
	}
	return t.flush()
}

func readyOf(ep api.InferenceEndpoint) string {
	return fmt.Sprintf("%d/%d", ep.ReadyReplicas, ep.Replicas)
}

func (a *app) newInferenceGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get <id|cluster/name>",
		Short: "Show an inference endpoint",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			ep, err := resolveEndpoint(ctxOf(cmd), c, args[0])
			if err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), endpointJSON(ep))
			}
			printEndpoint(cmd.OutOrStdout(), ep)
			return nil
		},
	}
}

// printEndpoint prints an endpoint as a property list. Env values are left
// out (they may hold secrets such as a Hugging Face token); -o json has them.
func printEndpoint(w io.Writer, ep api.InferenceEndpoint) {
	t := newTable(w, "Name:", ep.Name)
	t.row("ID:", ep.ID)
	if isSummary(ep) { // the user role sees no more
		t.row("Model:", ep.Model)
		t.row("Phase:", string(ep.Phase))
		t.row("URL:", ep.URL)
		_ = t.flush()
		return
	}
	t.row("Cluster:", fmt.Sprintf("%s (%s)", ep.ClusterName, ep.ClusterID))
	t.row("Runtime:", ep.Runtime)
	t.row("Model:", ep.Model)
	t.row("Phase:", string(ep.Phase))
	t.row("Message:", dash(ep.Message))
	t.row("Replicas:", readyOf(ep)+" ready")
	t.row("GPUs:", strconv.Itoa(ep.GPUs))
	t.row("CPU:", firstNonEmpty(ep.CPU, "runtime default"))
	t.row("Memory:", firstNonEmpty(ep.Memory, "runtime default"))
	t.row("Extra args:", dash(strings.Join(ep.ExtraArgs, " ")))
	t.row("Env:", envNames(ep.Env))
	t.row("URL:", ep.URL)
	t.row("Created:", fmtTime(ep.CreatedAt))
	t.row("Updated:", fmtTime(ep.UpdatedAt))
	_ = t.flush()
}

func envNames(env map[string]string) string {
	if len(env) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ") + " (values: -o json)"
}

func (a *app) newInferenceDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "delete <id|cluster/name>",
		Short: "Delete an inference endpoint (operator)",
		Long: "Delete an inference endpoint. The hub answers at once with phase Deleting; the\n" +
			"endpoint disappears from the list when the agent has removed it from the cluster.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			ctx := ctxOf(cmd)
			ep, err := resolveEndpoint(ctx, c, args[0])
			if err != nil {
				return err
			}
			var out api.InferenceEndpoint
			if err := c.do(ctx, http.MethodDelete, "/api/v1/inference/"+url.PathEscape(ep.ID), nil, &out, nil); err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), out)
			}
			printf(cmd.OutOrStdout(), "Inference endpoint %s (%s) on cluster %s is being deleted (phase %s).\n",
				out.Name, out.ID, out.ClusterName, out.Phase)
			return nil
		},
	}
}

// endpointURL is the -o json form of hubctl inference url.
type endpointURL struct {
	ID    string            `json:"id"`
	URL   string            `json:"url"`
	Phase api.EndpointPhase `json:"phase"`
}

func (a *app) newInferenceURLCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "url <id|cluster/name>",
		Short: "Print the OpenAI-compatible base URL of an inference endpoint",
		Long: "Print the endpoint's OpenAI-compatible base URL. Calls need an API token:\n\n" +
			"  curl \"$(hubctl inference url edge-1/qwen-small)/chat/completions\" \\\n" +
			"    -H \"Authorization: Bearer $HUB_TOKEN\" -H 'Content-Type: application/json' \\\n" +
			"    -d '{\"model\":\"qwen-small\",\"messages\":[{\"role\":\"user\",\"content\":\"Hello\"}]}'",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			ep, err := resolveEndpoint(ctxOf(cmd), c, args[0])
			if err != nil {
				return err
			}
			if ep.Phase != api.PhaseReady {
				printf(cmd.ErrOrStderr(), "Note: %s is %s; calls fail with 503 until it is Ready.\n", ep.Name, ep.Phase)
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), endpointURL{ID: ep.ID, URL: ep.URL, Phase: ep.Phase})
			}
			printf(cmd.OutOrStdout(), "%s\n", ep.URL)
			return nil
		},
	}
}
