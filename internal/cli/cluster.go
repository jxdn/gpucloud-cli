package cli

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/jxdn/gpucloud-api/api"
)

func (a *app) newClusterCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cluster",
		Short: "Manage connected Kubernetes clusters",
	}
	cmd.AddCommand(a.newClusterAddCmd(), a.newClusterListCmd(), a.newClusterGetCmd(), a.newClusterDeleteCmd())
	return cmd
}

func (a *app) newClusterAddCmd() *cobra.Command {
	var wait bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "add <name>",
		Short: "Add a cluster (admin) and print its agent install command",
		Long: "Add a cluster to the hub and print the command that installs the agent. Run that\n" +
			"command with kubectl pointed at the cluster. It contains the cluster's agent token,\n" +
			"which the hub shows only this once.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req := api.CreateClusterRequest{Name: args[0]}
			if err := req.Validate(); err != nil {
				return err
			}
			c, s, err := a.client()
			if err != nil {
				return err
			}
			ctx := ctxOf(cmd)
			var resp api.CreateClusterResponse
			if err := c.post(ctx, "/api/v1/clusters", req, &resp); err != nil {
				return err
			}
			if a.output == "json" {
				if err := printJSON(cmd.OutOrStdout(), resp); err != nil {
					return err
				}
			} else {
				printClusterAdded(ctx, cmd.OutOrStdout(), c, s, resp)
			}
			if !wait {
				return nil
			}
			return a.waitConnected(ctx, cmd.ErrOrStderr(), c, resp.Cluster, timeout)
		},
	}
	cmd.Flags().BoolVar(&wait, "wait", false, "wait until the agent connects")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "how long --wait waits")
	return cmd
}

// printClusterAdded prints the install command, the token warning and, for a
// private CA, how to get the CA the command needs (doc 11 §2.5).
func printClusterAdded(ctx context.Context, w io.Writer, c *Client, s *settings, resp api.CreateClusterResponse) {
	printf(w, "Cluster %s added (id %s, status %s).\n\n", resp.Cluster.Name, resp.Cluster.ID, resp.Cluster.Status)
	printf(w, "Install the agent by running this with kubectl pointed at the cluster:\n\n  %s\n\n", resp.InstallCommand)
	printf(w, "The command contains the cluster's agent token. It is shown only this once, and anyone\n"+
		"who has it can connect as this cluster: don't share it, log it or commit it.\n")
	if !resp.CARequired {
		return
	}
	printf(w, "\nThe hub uses a private CA, so the command reads it from gpucloud-ca.pem in the current\n"+
		"directory. Download it from %s/ca.pem (or the portal's Add cluster dialog)", s.conn.hub)
	var ca api.SystemCA
	if err := c.get(ctx, "/api/v1/system/ca", &ca); err == nil && ca.SHA256 != "" {
		printf(w, " and check\nthat `shasum -a 256 gpucloud-ca.pem` prints %s", ca.SHA256)
	}
	printf(w, ".\n")
	if s.conn.caFile != "" {
		printf(w, "If it is the CA you gave hubctl, you can copy it: cp %s gpucloud-ca.pem\n", strconv.Quote(s.conn.caFile))
	}
}

// waitConnected polls the cluster until its agent connects or timeout passes.
func (a *app) waitConnected(ctx context.Context, w io.Writer, c *Client, cl api.Cluster, timeout time.Duration) error {
	printf(w, "Waiting up to %s for the agent of %s to connect...\n", timeout, cl.Name)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	interval := a.env.PollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		var cur api.Cluster
		err := c.get(ctx, "/api/v1/clusters/"+url.PathEscape(cl.ID), &cur)
		if err == nil && cur.Status == api.ClusterConnected {
			printf(w, "Cluster %s is Connected.\n", cl.Name)
			return nil
		}
		if err != nil && ctx.Err() == nil {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("cluster %s did not connect within %s", cl.Name, timeout)
		case <-tick.C:
		}
	}
}

func (a *app) newClusterListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List clusters",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			var cls []api.Cluster
			if err := c.get(ctxOf(cmd), "/api/v1/clusters", &cls); err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), cls)
			}
			t := newTable(cmd.OutOrStdout(), "NAME", "ID", "STATUS", "NODES", "GPUS", "KUBERNETES", "AGENT", "LAST SEEN")
			for _, cl := range cls {
				t.row(cl.Name, cl.ID, string(cl.Status), strconv.Itoa(cl.NodeCount), strconv.Itoa(cl.GPUAllocatable),
					dash(cl.KubernetesVersion), dash(cl.AgentVersion), fmtTimePtr(cl.LastSeenAt, "-"))
			}
			return t.flush()
		},
	}
}

func (a *app) newClusterGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get <name|id>",
		Short: "Show a cluster",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			cl, err := resolveCluster(ctxOf(cmd), c, args[0])
			if err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), cl)
			}
			t := newTable(cmd.OutOrStdout(), "Name:", cl.Name)
			t.row("ID:", cl.ID)
			t.row("Status:", string(cl.Status))
			t.row("Kubernetes:", dash(cl.KubernetesVersion))
			t.row("Nodes:", strconv.Itoa(cl.NodeCount))
			t.row("GPUs:", strconv.Itoa(cl.GPUAllocatable))
			t.row("Agent:", dash(cl.AgentVersion))
			t.row("Last seen:", fmtTimePtr(cl.LastSeenAt, "-"))
			t.row("Created:", fmtTime(cl.CreatedAt))
			return t.flush()
		},
	}
}

func (a *app) newClusterDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "delete <name|id>",
		Short: "Delete a cluster from the hub (admin)",
		Long: "Delete a cluster and its inference endpoints from the hub. The cluster itself is not\n" +
			"touched; to remove the agent, run against the cluster:\n\n" +
			"  kubectl delete namespace,clusterrole,clusterrolebinding -l app.kubernetes.io/name=hub-agent",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			ctx := ctxOf(cmd)
			cl, err := resolveCluster(ctx, c, args[0])
			if err != nil {
				return err
			}
			if err := c.del(ctx, "/api/v1/clusters/"+url.PathEscape(cl.ID)); err != nil {
				return err
			}
			printf(cmd.OutOrStdout(), "Cluster %s (%s) deleted from the hub. To remove the agent from the cluster, run:\n"+
				"  kubectl delete namespace,clusterrole,clusterrolebinding -l app.kubernetes.io/name=hub-agent\n", cl.Name, cl.ID)
			return nil
		},
	}
}

// resolveCluster finds a cluster by ID or name through the list (spec 09
// §11.1). An exact ID wins over a name, since a name may look like an ID.
func resolveCluster(ctx context.Context, c *Client, arg string) (api.Cluster, error) {
	var cls []api.Cluster
	if err := c.get(ctx, "/api/v1/clusters", &cls); err != nil {
		return api.Cluster{}, err
	}
	for _, cl := range cls {
		if cl.ID == arg {
			return cl, nil
		}
	}
	for _, cl := range cls {
		if cl.Name == arg {
			return cl, nil
		}
	}
	return api.Cluster{}, fmt.Errorf("no cluster with name or ID %q (see hubctl cluster list)", arg)
}
