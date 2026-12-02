package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// GPU pods (spec 13 §1 item 5, §5.5, §6): hubctl pod offers | templates |
// create | list | get | stop | start | restart | delete | logs | exec |
// port-forward. No pod command calls /api/v1/clusters, so they all work for
// the user role (which gets 403 there): clusters are matched through offers.

func (a *app) newPodCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pod",
		Short: "GPU pods: pick a GPU offer, run a container on it, open a terminal",
		Long: "A GPU pod is a container with GPUs and a disk (/workspace) on a connected cluster.\n" +
			"Pick an offer (GPU model, free GPUs, CUDA, disk), create a pod from a template,\n" +
			"then open a terminal, read its logs or forward its ports. Stop keeps the disk;\n" +
			"delete removes the pod and its disk.",
		Example: "  hubctl pod offers --model H100 --gpus 2\n" +
			"  hubctl pod create my-pod --cluster gpu-a --model H100 --gpus 1 --template jupyter-pytorch --wait\n" +
			"  hubctl pod exec my-pod\n" +
			"  hubctl pod port-forward my-pod 8888 --show-token\n" +
			"  hubctl pod ssh my-pod\n" +
			"  hubctl pod stop my-pod && hubctl pod delete my-pod",
	}
	cmd.AddCommand(a.newPodOffersCmd(), a.newPodTemplatesCmd(), a.newPodCreateCmd(), a.newPodListCmd(),
		a.newPodGetCmd(), a.newPodActionCmd("stop"), a.newPodActionCmd("start"), a.newPodActionCmd("restart"),
		a.newPodDeleteCmd(), a.newPodLogsCmd(), a.newPodExecCmd(), a.newPodPortForwardCmd(),
		a.newPodSSHCmd(), a.newPodSSHConfigCmd(), a.newPodSSHProxyCmd(), a.newPodCpCmd())
	return cmd
}

// podError makes the pod routes' common answers readable.
func podError(err error) error {
	switch {
	case isHubStatus(err, http.StatusNotFound):
		return errors.New("no such pod (or not yours)")
	case isHubCode(err, api.CodePodNotRunning):
		return fmt.Errorf("the pod is not running: start it first with hubctl pod start (%w)", err)
	case isHubCode(err, api.CodeClusterNotConnected):
		return fmt.Errorf("the pod's cluster is offline (its agent is not connected): %w", err)
	}
	return err
}

func getPod(ctx context.Context, c *Client, id string) (api.Pod, error) {
	var p api.Pod
	err := c.get(ctx, "/api/v1/pods/"+url.PathEscape(id), &p)
	return p, err
}

// resolvePod finds a pod by ID (falling back to the name on a 404, since a
// name can look like an ID) or by name among the caller's pods.
func resolvePod(ctx context.Context, c *Client, arg string) (api.Pod, error) {
	if ids.IsPodID(arg) {
		p, err := getPod(ctx, c, arg)
		if err == nil || !isHubStatus(err, http.StatusNotFound) {
			return p, podError(err)
		}
	}
	var pods []api.Pod
	if err := c.get(ctx, "/api/v1/pods", &pods); err != nil {
		return api.Pod{}, err
	}
	for _, p := range pods {
		if p.Name == arg {
			return p, nil
		}
	}
	return api.Pod{}, fmt.Errorf("no pod named %q among your pods: use the pod ID (hubctl pod list --all shows everyone's)", arg)
}

// ---- offers ----

type offerFlags struct {
	model, cudaMin, cluster, sort string
	gpus, vramMinGiB, diskMin     int
}

// offerQuery builds the offers query: the model upper-cased, VRAM in MiB, and
// the cluster as an ID in the query or, given a name, a client-side filter
// on clusterName (so no /clusters call is needed). It validates like the hub.
func (f offerFlags) offerQuery() (api.OfferQuery, string, error) {
	q := api.OfferQuery{Model: api.GPUModel(strings.ToUpper(f.model)), GPUs: f.gpus, VRAMMinMiB: f.vramMinGiB * 1024,
		DiskMinGiB: f.diskMin, Sort: f.sort}
	if f.cudaMin != "" {
		v, err := api.ParseCUDAVersion(f.cudaMin)
		if err != nil {
			return q, "", fmt.Errorf("--cuda-min: %w", err)
		}
		q.CUDAMin = v
	}
	name := ""
	if ids.IsClusterID(f.cluster) {
		q.ClusterID = f.cluster
	} else {
		name = f.cluster
	}
	if _, err := api.ParseOfferQuery(q.Values()); err != nil {
		return q, "", err
	}
	return q, name, nil
}

func listOffers(ctx context.Context, c *Client, q api.OfferQuery, clusterName string) ([]api.GPUOffer, error) {
	var offers []api.GPUOffer
	path := "/api/v1/pods/offers"
	if v := q.Values().Encode(); v != "" {
		path += "?" + v
	}
	if err := c.get(ctx, path, &offers); err != nil {
		return nil, err
	}
	if clusterName == "" {
		return offers, nil
	}
	out := offers[:0]
	for _, o := range offers {
		if o.ClusterName == clusterName {
			out = append(out, o)
		}
	}
	return out, nil
}

func gib(mib int) string { return fmt.Sprintf("%.0f GiB", float64(mib)/1024) }

func (a *app) newPodOffersCmd() *cobra.Command {
	var f offerFlags
	cmd := &cobra.Command{
		Use:   "offers",
		Short: "List GPU offers: free GPUs by model, CUDA and disk across clusters",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			q, name, err := f.offerQuery()
			if err != nil {
				return err
			}
			c, _, err := a.client()
			if err != nil {
				return err
			}
			offers, err := listOffers(cmd.Context(), c, q, name)
			if err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), offers)
			}
			t := newTable(cmd.OutOrStdout(), "MODEL", "PRODUCT", "FREE", "MAX/POD", "VRAM", "CUDA", "CPU/GPU", "RAM/GPU", "DISK MAX", "PRICE/GPU-H", "CLUSTER", "NOTES")
			for _, o := range offers {
				var notes []string
				if o.Shared {
					notes = append(notes, "shared GPU")
				}
				if o.DiskNodeLocal {
					notes = append(notes, "disk is node-local")
				}
				if o.UnavailableReason != "" {
					notes = append(notes, o.UnavailableReason)
				}
				model := strings.TrimSpace(string(o.Model) + " " + o.Variant)
				t.row(model, o.GPUProduct, fmt.Sprintf("%d/%d", o.GPUFree, o.GPUTotal), strconv.Itoa(o.MaxGPUsPerPod),
					gib(o.GPUMemoryMiB), o.CUDA, fmt.Sprintf("%.1f", float64(o.CPUPerGPUMilli)/1000),
					gib(int(o.MemoryPerGPUBytes>>20)), fmt.Sprintf("%d GiB", o.MaxDiskGiB), offerPrice(o), o.ClusterName, dash(strings.Join(notes, ", ")))
			}
			return t.flush()
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.model, "model", "", "GPU model: A40, H100, H200, B200, RTXA6000, RTX6000Ada or RTXPRO6000")
	fl.IntVar(&f.gpus, "gpus", 0, "GPUs you need in one pod")
	fl.IntVar(&f.vramMinGiB, "vram-min", 0, "minimum GPU memory, GiB")
	fl.StringVar(&f.cudaMin, "cuda-min", "", "minimum CUDA version the driver supports, e.g. 12.4")
	fl.IntVar(&f.diskMin, "disk-min", 0, "minimum disk, GiB")
	fl.StringVar(&f.cluster, "cluster", "", "cluster name or ID")
	fl.StringVar(&f.sort, "sort", "", "sort by free, vram or cuda (default free)")
	return cmd
}

// offerPrice is an offer's price per GPU-hour, "-" when none is set.
func offerPrice(o api.GPUOffer) string {
	if o.PricePerHourMicros == nil {
		return "-"
	}
	return "≈ " + api.FormatMicros(*o.PricePerHourMicros)
}

// ---- templates ----

func listTemplates(ctx context.Context, c *Client) ([]api.PodTemplate, error) {
	var tpls []api.PodTemplate
	return tpls, c.get(ctx, "/api/v1/pods/templates", &tpls)
}

func portsText(ports []api.PodPort) string {
	var s []string
	for _, p := range ports {
		s = append(s, strconv.Itoa(p.Port)+map[bool]string{true: "/" + p.Name, false: ""}[p.Name != ""])
	}
	return dash(strings.Join(s, ","))
}

func (a *app) newPodTemplatesCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "templates",
		Short: "List pod templates (images with defaults)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			tpls, err := listTemplates(cmd.Context(), c)
			if err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), tpls)
			}
			t := newTable(cmd.OutOrStdout(), "ID", "NAME", "MIN CUDA", "MIN VRAM", "DISK", "PORTS")
			for _, tp := range tpls {
				vram := "-"
				if tp.MinVRAMMiB > 0 {
					vram = gib(tp.MinVRAMMiB)
				}
				t.row(tp.ID, tp.DisplayName, tp.MinCUDA.String(), vram, fmt.Sprintf("%d/%d GiB", tp.DefaultDiskGiB, tp.MinDiskGiB), portsText(tp.Ports))
			}
			return t.flush()
		},
	}
}

// ---- create ----

type createFlags struct {
	cluster, gpuProduct, model, template, image string
	gpus, disk                                  int
	env, ports, command, args                   []string
	wait                                        bool
	timeout                                     time.Duration
}

// podCreateFlagNames must stay in line with the portal's CLI preview
// (podCreateCommand): tests pin them.
var podCreateFlagNames = []string{"cluster", "gpu-product", "gpus", "disk", "template", "image", "env", "port"}

// parsePodPort reads P or P:name.
func parsePodPort(s string) (api.PodPort, error) {
	num, name, _ := strings.Cut(s, ":")
	p, err := strconv.Atoi(num)
	if err != nil || p < 1 || p > 65535 {
		return api.PodPort{}, fmt.Errorf("--port %q: want PORT or PORT:name with a port of 1-65535", s)
	}
	return api.PodPort{Port: p, Name: name}, nil
}

// request builds the CreatePodRequest from the flags, the chosen offer and
// the template. Unset ports, command and args stay nil (the template's).
func (f createFlags) request(name string, offer api.GPUOffer, tpl api.PodTemplate) (api.CreatePodRequest, error) {
	r := api.CreatePodRequest{ClusterID: offer.ClusterID, Name: name, Template: tpl.ID, Image: f.image,
		GPUProduct: offer.GPUProduct, GPUs: f.gpus, DiskGiB: f.disk, Command: f.command, Args: f.args}
	if r.DiskGiB == 0 {
		r.DiskGiB = tpl.DefaultDiskGiB
	}
	for _, kv := range f.env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return r, fmt.Errorf("--env %q: want KEY=VALUE", kv)
		}
		if r.Env == nil {
			r.Env = map[string]string{}
		}
		r.Env[k] = v
	}
	for _, s := range f.ports {
		p, err := parsePodPort(s)
		if err != nil {
			return r, err
		}
		r.Ports = append(r.Ports, p)
	}
	return r, r.Validate(tpl, true)
}

// chooseOffer picks the offer on the cluster (name or ID): the exact GPU
// product, or with --model the first offer of that model that fits the GPU
// count, else the first of that model.
func (f createFlags) chooseOffer(offers []api.GPUOffer) (api.GPUOffer, error) {
	var onCluster []api.GPUOffer
	for _, o := range offers {
		if o.ClusterID == f.cluster || o.ClusterName == f.cluster {
			onCluster = append(onCluster, o)
		}
	}
	if len(onCluster) == 0 {
		return api.GPUOffer{}, fmt.Errorf("no GPU offers on cluster %q (see hubctl pod offers)", f.cluster)
	}
	if f.gpuProduct != "" {
		for _, o := range onCluster {
			if o.GPUProduct == f.gpuProduct {
				return o, nil
			}
		}
		return api.GPUOffer{}, fmt.Errorf("cluster %q has no offer for GPU product %q (see hubctl pod offers --cluster %s)", f.cluster, f.gpuProduct, f.cluster)
	}
	model := api.GPUModel(strings.ToUpper(f.model))
	var first *api.GPUOffer
	for i, o := range onCluster {
		if o.Model != model {
			continue
		}
		if o.MaxGPUsPerPod >= f.gpus {
			return o, nil
		}
		if first == nil {
			first = &onCluster[i]
		}
	}
	if first != nil {
		return *first, nil
	}
	return api.GPUOffer{}, fmt.Errorf("cluster %q has no %s offer (see hubctl pod offers --cluster %s)", f.cluster, model, f.cluster)
}

func (a *app) newPodCreateCmd() *cobra.Command {
	var f createFlags
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a GPU pod from a template on an offer",
		Example: "  hubctl pod create my-pod --cluster gpu-a --gpu-product NVIDIA-H100-80GB-HBM3 --gpus 2 --disk 100 --template jupyter-pytorch\n" +
			"  hubctl pod create my-pod --cluster gpu-a --model H100 --template jupyter-pytorch --env WANDB_MODE=offline --wait",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if (f.gpuProduct == "") == (f.model == "") {
				return errors.New("give exactly one of --gpu-product and --model")
			}
			c, _, err := a.client()
			if err != nil {
				return err
			}
			ctx, out := cmd.Context(), cmd.OutOrStdout()
			q := api.OfferQuery{}
			if ids.IsClusterID(f.cluster) {
				q.ClusterID = f.cluster
			}
			offers, err := listOffers(ctx, c, q, "")
			if err != nil {
				return err
			}
			offer, err := f.chooseOffer(offers)
			if err != nil {
				return err
			}
			if f.model != "" {
				printf(cmd.ErrOrStderr(), "Using GPU product %s on cluster %s.\n", offer.GPUProduct, offer.ClusterName)
			}
			tpls, err := listTemplates(ctx, c)
			if err != nil {
				return err
			}
			i := slices.IndexFunc(tpls, func(t api.PodTemplate) bool { return t.ID == f.template })
			if i < 0 {
				return fmt.Errorf("no template %q (see hubctl pod templates)", f.template)
			}
			req, err := f.request(args[0], offer, tpls[i])
			if err != nil {
				return err
			}
			var p api.Pod
			if err := c.post(ctx, "/api/v1/pods", req, &p); err != nil {
				return err
			}
			if a.output == "json" && !f.wait {
				return printJSON(out, p)
			}
			printf(out, "Pod %s created on cluster %s (id %s, %s x%d, phase %s).\n", p.Name, p.ClusterName, p.ID, p.Model, p.GPUs, p.Phase)
			if !f.wait {
				return nil
			}
			return a.waitRunning(ctx, out, c, p, f.timeout)
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.cluster, "cluster", "", "cluster name or ID (required)")
	fl.StringVar(&f.gpuProduct, "gpu-product", "", "exact GPU product label from the offer, e.g. NVIDIA-H100-80GB-HBM3")
	fl.StringVar(&f.model, "model", "", "GPU model (A40, H100, H200, B200, RTXA6000, RTX6000Ada, RTXPRO6000): picks a fitting offer on the cluster")
	fl.IntVar(&f.gpus, "gpus", 1, "number of GPUs")
	fl.IntVar(&f.disk, "disk", 0, "disk size in GiB, mounted at /workspace (default: the template's)")
	fl.StringVar(&f.template, "template", "", "template ID (see hubctl pod templates; required)")
	fl.StringVar(&f.image, "image", "", "image for the custom template (operators and admins, when allowed)")
	fl.StringArrayVar(&f.env, "env", nil, "environment variable KEY=VALUE (repeatable)")
	fl.StringArrayVar(&f.ports, "port", nil, "port to expose, PORT or PORT:name (repeatable; default: the template's)")
	fl.StringArrayVar(&f.command, "command", nil, "command, one item per flag (default: the template's)")
	fl.StringArrayVar(&f.args, "arg", nil, "argument, one item per flag (default: the template's)")
	fl.BoolVar(&f.wait, "wait", false, "wait until the pod is Running (exit 1 if it fails)")
	fl.DurationVar(&f.timeout, "timeout", 10*time.Minute, "how long --wait waits")
	_ = cmd.MarkFlagRequired("cluster")
	_ = cmd.MarkFlagRequired("template")
	cmd.MarkFlagsMutuallyExclusive("gpu-product", "model")
	return cmd
}

// waitRunning polls the pod until Running (nil) or Failed (an error with its
// message), printing phase changes. Hub 5xx and connection errors retry.
func (a *app) waitRunning(ctx context.Context, w io.Writer, c *Client, p api.Pod, timeout time.Duration) error {
	printf(w, "Waiting up to %s for a GPU and for %s to be Running...\n", timeout, p.Name)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	interval := a.env.PollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	last := ""
	for {
		cur, err := getPod(ctx, c, p.ID)
		var he *HubError
		switch {
		case err != nil && ctx.Err() != nil:
		case errors.As(err, &he) && he.Status < http.StatusInternalServerError:
			return podError(err)
		case err != nil:
			printf(w, "  hub not answering, retrying: %v\n", err)
		default:
			line := string(cur.Phase)
			if cur.Message != "" {
				line += ": " + cur.Message
			}
			if line != last {
				printf(w, "  %s\n", line)
				last = line
			}
			switch cur.Phase {
			case api.PodRunning:
				printf(w, "Pod %s is Running on node %s. Open a terminal: hubctl pod exec %s\n", cur.Name, dash(cur.Node), cur.Name)
				return nil
			case api.PodFailed:
				return fmt.Errorf("pod %s failed: %s", cur.Name, cur.Message)
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("pod %s is not Running after %s (last phase: %s)", p.Name, timeout, dash(last))
		case <-tick.C:
		}
	}
}

// ---- list, get ----

func age(t time.Time, now time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func cut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func (a *app) newPodListCmd() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List your GPU pods (admins: --all for everyone's)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			path := "/api/v1/pods"
			if all {
				path += "?all=true"
			}
			var pods []api.Pod
			if err := c.get(cmd.Context(), path, &pods); err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), pods)
			}
			head := []string{"NAME", "ID", "MODEL", "CLUSTER", "NODE", "PHASE", "GPU-H", "AGE", "MESSAGE"}
			if all {
				head = append([]string{"OWNER"}, head...)
			}
			t := newTable(cmd.OutOrStdout(), head...)
			now := time.Now()
			for _, p := range pods {
				phase := string(p.Phase)
				if p.Orphaned {
					phase += " (orphaned)"
				}
				row := []string{p.Name, p.ID, fmt.Sprintf("%s×%d", p.Model, p.GPUs), p.ClusterName, dash(p.Node), phase,
					fmt.Sprintf("%.1f", float64(p.GPUSeconds)/3600), age(p.CreatedAt, now), dash(cut(p.Message, 60))}
				if all {
					row = append([]string{p.OwnerName}, row...)
				}
				t.row(row...)
			}
			return t.flush()
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "everyone's pods (admins)")
	return cmd
}

// jupyterPort is the pod's Jupyter port: the one named jupyter, else 8888.
func jupyterPort(p api.Pod) int {
	for _, pt := range p.Ports {
		if pt.Name == "jupyter" {
			return pt.Port
		}
	}
	return 8888
}

func (a *app) newPodGetCmd() *cobra.Command {
	var showEnv, showToken bool
	cmd := &cobra.Command{
		Use:   "get <pod>",
		Short: "Show a GPU pod (name or ID)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			p, err := resolvePod(cmd.Context(), c, args[0])
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			if a.output == "json" {
				return printJSON(w, p)
			}
			kv := func(k, v string) { printf(w, "%-13s %s\n", k+":", v) }
			kv("Name", p.Name)
			kv("ID", p.ID)
			kv("Owner", p.OwnerName)
			kv("Cluster", p.ClusterName)
			kv("Node", dash(p.Node))
			kv("Phase", string(p.Phase)+map[bool]string{true: " (orphaned)", false: ""}[p.Orphaned])
			kv("Message", dash(p.Message))
			kv("Desired", string(p.Desired))
			kv("Template", p.Template)
			kv("Image", p.Image)
			kv("GPU", fmt.Sprintf("%s x%d (%s)", p.Model, p.GPUs, p.GPUProduct))
			kv("CPU / memory", p.CPU+" / "+p.Memory)
			kv("Disk", fmt.Sprintf("%d GiB at /workspace", p.DiskGiB))
			kv("Ports", portsText(p.Ports))
			kv("GPU-hours", fmt.Sprintf("%.1f", float64(p.GPUSeconds)/3600))
			kv("Scheduled", fmtTimePtr(p.ScheduledAt, "-"))
			kv("Running", fmtTimePtr(p.RunningAt, "-"))
			kv("Created", fmtTime(p.CreatedAt))
			keys := make([]string, 0, len(p.Env))
			for k := range p.Env {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				v := "***"
				if showEnv {
					v = p.Env[k]
				}
				kv("Env", k+"="+v)
			}
			if p.JupyterToken != "" {
				if showToken {
					kv("Jupyter token", p.JupyterToken)
					printf(w, "Open: hubctl pod port-forward %s %d, then http://localhost:%d/lab?token=%s\n", p.Name, jupyterPort(p), jupyterPort(p), p.JupyterToken)
				} else {
					kv("Jupyter token", "*** (--show-token)")
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&showEnv, "show-env", false, "show environment values")
	cmd.Flags().BoolVar(&showToken, "show-token", false, "show the Jupyter token and URL")
	return cmd
}

// ---- stop, start, restart, delete ----

func (a *app) newPodActionCmd(action string) *cobra.Command {
	short := map[string]string{
		"stop":    "Stop a GPU pod: frees the GPU, keeps the disk",
		"start":   "Start a stopped GPU pod (it may wait for a free GPU)",
		"restart": "Restart a GPU pod's container on the same node",
	}[action]
	return &cobra.Command{
		Use:   action + " <pod>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			p, err := resolvePod(cmd.Context(), c, args[0])
			if err != nil {
				return err
			}
			var got api.Pod
			if err := c.post(cmd.Context(), "/api/v1/pods/"+url.PathEscape(p.ID)+"/"+action, nil, &got); err != nil {
				return podError(err)
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), got)
			}
			printf(cmd.OutOrStdout(), "Pod %s: %s requested (phase %s).\n", p.Name, action, dash(string(got.Phase)))
			return nil
		},
	}
}

// isTerminal reports whether r is a terminal.
func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func (a *app) newPodDeleteCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "delete <pod>",
		Short: "Delete a GPU pod and its disk",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			p, err := resolvePod(cmd.Context(), c, args[0])
			if err != nil {
				return err
			}
			if !yes {
				if !isTerminal(cmd.InOrStdin()) {
					return errors.New("refusing to delete without confirmation: pass --yes (no terminal to ask on)")
				}
				printf(cmd.ErrOrStderr(), "Deletes the pod and its disk (/workspace). This cannot be undone.\n")
				typed, err := promptLine(newLineReader(cmd.InOrStdin()), cmd.ErrOrStderr(), "Type the pod name ("+p.Name+") to confirm: ", "pod name")
				if err != nil {
					return err
				}
				if typed != p.Name {
					return errors.New("the name doesn't match: nothing deleted")
				}
			}
			if err := c.del(cmd.Context(), "/api/v1/pods/"+url.PathEscape(p.ID)); err != nil {
				return podError(err)
			}
			printf(cmd.OutOrStdout(), "Pod %s is being deleted, with its disk.\n", p.Name)
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "don't ask for confirmation")
	return cmd
}

// ---- logs ----

// stream opens a GET whose body is read as it arrives: no overall timeout
// and no size cap. The caller closes the body.
func (c *Client) stream(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	hc := *c.http
	hc.Timeout = 0
	resp, err := hc.Do(req)
	if err != nil {
		return nil, transportError(c.base, err)
	}
	if resp.StatusCode >= 300 {
		defer func() { _ = resp.Body.Close() }()
		return nil, decodeHubError(resp)
	}
	return resp, nil
}

func (a *app) newPodLogsCmd() *cobra.Command {
	var follow, previous bool
	var tail int
	cmd := &cobra.Command{
		Use:   "logs <pod>",
		Short: "Print a GPU pod's logs (-f to follow)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
			defer stop()
			p, err := resolvePod(ctx, c, args[0])
			if err != nil {
				return err
			}
			q := url.Values{}
			if follow {
				q.Set("follow", "true")
			}
			if previous {
				q.Set("previous", "true")
			}
			if tail > 0 {
				q.Set("tailLines", strconv.Itoa(tail))
			}
			path := "/api/v1/pods/" + url.PathEscape(p.ID) + "/logs"
			if len(q) > 0 {
				path += "?" + q.Encode()
			}
			resp, err := c.stream(ctx, path)
			if err != nil {
				return podError(err)
			}
			defer func() { _ = resp.Body.Close() }()
			_, err = io.Copy(cmd.OutOrStdout(), resp.Body)
			if ctx.Err() != nil {
				return nil // Ctrl-C ends a follow cleanly
			}
			return err
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep streaming new lines")
	cmd.Flags().IntVar(&tail, "tail", 0, "only the last N lines (default: all)")
	cmd.Flags().BoolVar(&previous, "previous", false, "the previous container's logs (after a restart)")
	return cmd
}
