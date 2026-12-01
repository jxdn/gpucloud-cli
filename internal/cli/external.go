package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"

	"github.com/spf13/cobra"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
)

// External endpoints (spec 12 §8): OpenAI-compatible servers outside the
// platform's clusters, called through the hub and metered like any endpoint.

const externalPath = "/api/v1/external-endpoints"

func (a *app) newExternalCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "external",
		Aliases: []string{"ext"},
		Short:   "Manage external endpoints (OpenAI-compatible servers outside the clusters)",
		Long: "External endpoints are OpenAI-compatible servers outside the platform's clusters,\n" +
			"such as a vLLM at http://10.1.2.3:8000/v1. Admins add them; everyone calls them\n" +
			"through the hub's URL with a hub token, and the LiteLLM add-on meters the calls.\n\n" +
			"They are addressed by ID (ext-...) or name.",
	}
	cmd.AddCommand(a.newExternalAddCmd(), a.newExternalListCmd(), a.newExternalGetCmd(), a.newExternalDeleteCmd())
	return cmd
}

func (a *app) newExternalAddCmd() *cobra.Command {
	var (
		upstream, model, displayName string
		keyStdin, askKey             bool
	)
	cmd := &cobra.Command{
		Use:   "add <name> --url <base URL> --model <upstream model>",
		Short: "Add an external endpoint (admin)",
		Long: "Add an OpenAI-compatible server. --url is its base URL up to and including /v1;\n" +
			"--model is the model ID it serves. The optional API key is never shown again:\n" +
			"pass it on stdin with --api-key-stdin, or type it with --ask-api-key.\n\n" +
			"Example:\n" +
			"  hubctl inference external add lab-vllm --url http://10.1.2.3:8000/v1 \\\n" +
			"    --model meta-llama/Llama-3.1-8B-Instruct",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if keyStdin && askKey {
				return errors.New("use --api-key-stdin or --ask-api-key, not both")
			}
			req := api.CreateExternalEndpointRequest{Name: args[0], DisplayName: displayName, UpstreamURL: upstream, Model: model}
			if keyStdin || askKey {
				key, err := a.readSecret(newLineReader(cmd.InOrStdin()), keyStdin, "API key: ", "API key")
				if err != nil {
					return err
				}
				req.APIKey = key
			}
			if err := req.Validate(); err != nil {
				return err
			}
			c, _, err := a.client()
			if err != nil {
				return err
			}
			var out api.ExternalEndpoint
			if err := c.post(ctxOf(cmd), externalPath, req, &out); err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), out)
			}
			printf(cmd.OutOrStdout(), "External endpoint %s (%s) added. Call it at:\n  %s\n", out.Name, out.ID, out.URL)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&upstream, "url", "", "the server's base URL, up to and including /v1 (required)")
	f.StringVar(&model, "model", "", "the model ID the server serves (required)")
	f.StringVar(&displayName, "display-name", "", "a friendly name")
	f.BoolVar(&keyStdin, "api-key-stdin", false, "read the server's API key from stdin")
	f.BoolVar(&askKey, "ask-api-key", false, "prompt for the server's API key")
	_ = cmd.MarkFlagRequired("url")
	_ = cmd.MarkFlagRequired("model")
	return cmd
}

func (a *app) newExternalListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List external endpoints",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			var eps []api.ExternalEndpoint
			if err := c.get(ctxOf(cmd), externalPath, &eps); err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			admin := len(eps) > 0 && eps[0].UpstreamURL != ""
			if a.output == "json" {
				if admin {
					return printJSON(w, eps)
				}
				out := make([]api.ExternalEndpointSummary, len(eps))
				for i, e := range eps {
					out[i] = e.Summary()
				}
				return printJSON(w, out)
			}
			if !admin {
				t := newTable(w, "NAME", "ID", "HEALTH", "MODEL", "URL")
				for _, e := range eps {
					t.row(e.Name, e.ID, string(e.Health), e.Model, e.URL)
				}
				return t.flush()
			}
			t := newTable(w, "NAME", "ID", "HEALTH", "MODEL", "UPSTREAM", "CREATED")
			for _, e := range eps {
				t.row(e.Name, e.ID, string(e.Health), e.Model, e.UpstreamURL, fmtTime(e.CreatedAt))
			}
			return t.flush()
		},
	}
}

func (a *app) newExternalGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get <id|name>",
		Short: "Show an external endpoint",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			e, err := resolveExternal(ctxOf(cmd), c, args[0])
			if err != nil {
				return err
			}
			if a.output == "json" {
				if e.UpstreamURL == "" {
					return printJSON(cmd.OutOrStdout(), e.Summary())
				}
				return printJSON(cmd.OutOrStdout(), e)
			}
			printExternal(cmd.OutOrStdout(), e)
			return nil
		},
	}
}

func printExternal(w io.Writer, e api.ExternalEndpoint) {
	t := newTable(w, "Name:", e.Name)
	t.row("ID:", e.ID)
	t.row("Display name:", dash(e.DisplayName))
	t.row("Model:", e.Model)
	t.row("Health:", string(e.Health))
	t.row("URL:", e.URL)
	if e.UpstreamURL != "" { // admins only
		t.row("Health message:", dash(e.HealthMessage))
		t.row("Checked:", fmtTimePtr(e.CheckedAt, "-"))
		t.row("Upstream:", e.UpstreamURL)
		key := "none"
		if e.HasAPIKey {
			key = "set (never shown)"
		}
		t.row("API key:", key)
		t.row("Created:", fmtTime(e.CreatedAt))
	}
	_ = t.flush()
}

func (a *app) newExternalDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "delete <id|name>",
		Short: "Delete an external endpoint (admin)",
		Long:  "Delete an external endpoint. Calls to its URL stop at once; its usage history stays.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			ctx := ctxOf(cmd)
			e, err := resolveExternal(ctx, c, args[0])
			if err != nil {
				return err
			}
			if err := c.del(ctx, externalPath+"/"+url.PathEscape(e.ID)); err != nil {
				return err
			}
			printf(cmd.OutOrStdout(), "External endpoint %s (%s) deleted.\n", e.Name, e.ID)
			return nil
		},
	}
}

// resolveExternal finds an external endpoint by ID or name.
func resolveExternal(ctx context.Context, c *Client, ref string) (api.ExternalEndpoint, error) {
	var e api.ExternalEndpoint
	if ids.IsExternalEndpointID(ref) {
		err := c.get(ctx, externalPath+"/"+url.PathEscape(ref), &e)
		return e, err
	}
	var eps []api.ExternalEndpoint
	if err := c.get(ctx, externalPath, &eps); err != nil {
		return e, err
	}
	for _, x := range eps {
		if x.Name == ref {
			return x, nil
		}
	}
	return e, fmt.Errorf("no external endpoint named %q", ref)
}
