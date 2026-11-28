package cli

import (
	"context"
	"net/url"

	"github.com/spf13/cobra"

	"github.com/jxdn/gpucloud-api/api"
)

func (a *app) newTokenCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "token",
		Short: "Manage your personal API tokens",
		Long: "Personal API tokens (hub_pat_...) work for hubctl, kubectl through the hub and\n" +
			"OpenAI-compatible clients. A token acts with your current role.",
	}
	cmd.AddCommand(a.newTokenListCmd(), a.newTokenCreateCmd(), a.newTokenRevokeCmd())
	return cmd
}

func (a *app) newTokenListCmd() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List your API tokens (--all: every user's, admin)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			path := "/api/v1/tokens"
			if all {
				path = "/api/v1/admin/tokens"
			}
			var toks []api.APIToken
			if err := c.get(ctxOf(cmd), path, &toks); err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), toks)
			}
			header := []string{"ID", "NAME", "PREFIX", "EXPIRES", "LAST USED", "CREATED"}
			if all {
				header = append(header, "USER")
			}
			t := newTable(cmd.OutOrStdout(), header...)
			for _, tok := range toks {
				row := []string{tok.ID, tok.Name, tok.Prefix, fmtTimePtr(tok.ExpiresAt, "never"),
					fmtTimePtr(tok.LastUsedAt, "-"), fmtTime(tok.CreatedAt)}
				if all {
					row = append(row, tok.UserID)
				}
				t.row(row...)
			}
			return t.flush()
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "list every user's tokens (admin)")
	return cmd
}

func (a *app) newTokenCreateCmd() *cobra.Command {
	var expires string
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create an API token; the secret is printed once",
		Long: "Create a personal API token. The secret is printed to stdout once and can't be\n" +
			"shown again; the other messages go to stderr, so `hubctl token create ci > token` works.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req := api.CreateTokenRequest{Name: args[0], ExpiresIn: expires}
			if err := req.Validate(); err != nil {
				return err
			}
			c, _, err := a.client()
			if err != nil {
				return err
			}
			var resp api.CreateTokenResponse
			if err := c.post(ctxOf(cmd), "/api/v1/tokens", req, &resp); err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), resp)
			}
			printf(cmd.ErrOrStderr(), "Created token %q (%s), expires %s.\nThis is the only time the secret is shown: store it now.\n",
				resp.Token.Name, resp.Token.ID, fmtTimePtr(resp.Token.ExpiresAt, "never"))
			printf(cmd.OutOrStdout(), "%s\n", resp.Secret)
			return nil
		},
	}
	cmd.Flags().StringVar(&expires, "expires", "", "lifetime as a Go duration, e.g. 720h; 0 = never, if the hub allows it (default: the hub's)")
	return cmd
}

func (a *app) newTokenRevokeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "revoke <id|name>",
		Short: "Revoke an API token (yours by ID or name; admins: anyone's by ID)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, s, err := a.client()
			if err != nil {
				return err
			}
			ctx := ctxOf(cmd)
			id, err := resolveTokenID(ctx, c, args[0])
			if err != nil {
				return err
			}
			if err := c.del(ctx, "/api/v1/tokens/"+url.PathEscape(id)); err != nil {
				return err
			}
			printf(cmd.OutOrStdout(), "Token %s revoked.\n", id)
			if s.savedHub && id == s.cfg.TokenID {
				printf(cmd.ErrOrStderr(), "That was the token hubctl itself uses: run hubctl login again.\n")
			}
			return nil
		},
	}
}

// resolveTokenID finds one of the caller's tokens by ID or name. Anything
// else is passed on as an ID, so admins can revoke other users' tokens.
func resolveTokenID(ctx context.Context, c *Client, arg string) (string, error) {
	var toks []api.APIToken
	if err := c.get(ctx, "/api/v1/tokens", &toks); err != nil {
		return "", err
	}
	for _, t := range toks {
		if t.ID == arg {
			return t.ID, nil
		}
	}
	for _, t := range toks {
		if t.Name == arg {
			return t.ID, nil
		}
	}
	return arg, nil
}
