package cli

import (
	"context"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/jxdn/gpucloud-api/api"
)

func (a *app) newRuntimeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "runtime",
		Short: "Show the inference runtimes the hub offers",
	}
	cmd.AddCommand(a.newRuntimeListCmd())
	return cmd
}

func (a *app) newRuntimeListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List inference runtimes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			rts, err := listRuntimes(ctxOf(cmd), c)
			if err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), rts)
			}
			t := newTable(cmd.OutOrStdout(), "ID", "NAME", "REQUIRES GPU", "DEFAULT GPUS", "DEFAULT CPU", "DEFAULT MEMORY", "MODEL EXAMPLE")
			for _, rt := range rts {
				t.row(rt.ID, rt.DisplayName, yesNo(rt.RequiresGPU), strconv.Itoa(rt.DefaultGPUs),
					dash(rt.DefaultCPU), dash(rt.DefaultMemory), dash(rt.ModelHint))
			}
			return t.flush()
		},
	}
}

// listRuntimes returns the runtimes the hub lets users deploy (spec 09 §7.1).
func listRuntimes(ctx context.Context, c *Client) ([]api.Runtime, error) {
	var rts []api.Runtime
	if err := c.get(ctx, "/api/v1/runtimes", &rts); err != nil {
		return nil, err
	}
	return rts, nil
}
