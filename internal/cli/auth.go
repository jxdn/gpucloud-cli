package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jxdn/gpucloud-api/api"
)

// maxLoginAttempts bounds the token names hubctl login tries: hubctl@host,
// then hubctl@host-2 … hubctl@host-5. Every attempt counts against the hub's
// login rate limit (5 per minute per user and IP, doc 10 §8), so this stays small.
const maxLoginAttempts = 5

func (a *app) newLoginCmd() *cobra.Command {
	var provider, username, expires string
	var passwordStdin bool
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Log in and save an API token for hubctl",
		Long: "Log in with your username and password. hubctl creates a personal API token named\n" +
			"hubctl@<hostname> (30 days by default) and saves it, with --hub, --ca-file and\n" +
			"--proxy-url, in ~/.config/hubctl/config.json (mode 0600). The password is never saved.",
		Example: "  hubctl login --hub https://10.0.0.5 --ca-file gpucloud-ca.pem --username admin\n" +
			"  printf '%s\\n' \"$PASSWORD\" | hubctl login --username admin --password-stdin",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if expires != "" {
				if err := (api.CreateTokenRequest{Name: "x", ExpiresIn: expires}).Validate(); err != nil {
					return fmt.Errorf("--expires: %w", err)
				}
			}
			s, err := a.resolve()
			if err != nil {
				return err
			}
			c, err := s.conn.newClient("")
			if err != nil {
				return err
			}
			ctx := ctxOf(cmd)
			if provider == "" {
				// Also checks that the hub is reachable and trusted before
				// asking for a password.
				if provider, err = pickProvider(ctx, c); err != nil {
					return err
				}
			}
			lines := newLineReader(cmd.InOrStdin())
			if username == "" {
				if passwordStdin {
					return errors.New("--password-stdin needs --username")
				}
				if username, err = promptLine(lines, cmd.ErrOrStderr(), "Username: ", "username"); err != nil {
					return err
				}
			}
			password, err := a.readSecret(lines, passwordStdin, "Password: ", "password")
			if err != nil {
				return err
			}
			host, err := a.env.Hostname()
			if err != nil {
				host = ""
			}
			req := api.CreateTokenWithPasswordRequest{
				LoginRequest: api.LoginRequest{Provider: provider, Username: username, Password: password},
				ExpiresIn:    expires, // empty: the hub's default for hubctl login, 720h
			}
			resp, err := createLoginToken(ctx, c, req, host)
			if err != nil {
				return loginError(err, username)
			}

			cfg := Config{
				Hub: s.conn.hub, CAFile: s.conn.caFile, ProxyURL: s.conn.proxyURL,
				Provider: provider, Username: api.NormalizeUsername(username),
				Token: resp.Secret, TokenID: resp.Token.ID, TokenName: resp.Token.Name,
			}
			if err := saveConfig(s.cfgPath, cfg); err != nil {
				return err
			}
			printf(cmd.OutOrStdout(), "Logged in to %s as %s.\nAPI token %q (%s) expires %s; saved in %s.\n",
				cfg.Hub, cfg.Username, resp.Token.Name, resp.Token.ID, fmtTimePtr(resp.Token.ExpiresAt, "never"), s.cfgPath)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&provider, "provider", "", "login provider ID (default: the hub's only provider)")
	f.StringVar(&username, "username", "", "username (default: prompt)")
	f.BoolVar(&passwordStdin, "password-stdin", false, "read the password from the first line of stdin")
	f.StringVar(&expires, "expires", "", "token lifetime as a Go duration, e.g. 720h (default: the hub's, 720h)")
	return cmd
}

// pickProvider returns the hub's only login provider, or asks for --provider
// when there are several (doc 10 §12).
func pickProvider(ctx context.Context, c *Client) (string, error) {
	var ps []api.ProviderInfo
	if err := c.get(ctx, "/api/v1/auth/providers", &ps); err != nil {
		return "", err
	}
	switch len(ps) {
	case 0:
		return "", errors.New("the hub offers no login providers")
	case 1:
		return ps[0].ID, nil
	}
	names := make([]string, len(ps))
	for i, p := range ps {
		names[i] = fmt.Sprintf("%s (%s)", p.ID, p.DisplayName)
	}
	return "", fmt.Errorf("the hub has several login providers, pick one with --provider: %s", strings.Join(names, ", "))
}

// loginTokenNames are the token names hubctl login tries, in order.
func loginTokenNames(hostname string) []string {
	host := strings.Map(func(r rune) rune {
		if r <= ' ' || r == 0x7f {
			return -1 // no spaces or control characters in token names
		}
		return r
	}, hostname)
	if host == "" {
		host = "unknown"
	}
	base := "hubctl@" + host
	if room := api.MaxTokenNameLen - len("-9"); len(base) > room {
		base = base[:room]
	}
	names := []string{base}
	for i := 2; i <= maxLoginAttempts; i++ {
		names = append(names, fmt.Sprintf("%s-%d", base, i))
	}
	return names
}

// createLoginToken calls POST /api/v1/auth/token, moving on to the next
// token name while the name is taken (409, e.g. an earlier login from this
// host that was never logged out).
func createLoginToken(ctx context.Context, c *Client, req api.CreateTokenWithPasswordRequest, hostname string) (*api.CreateTokenResponse, error) {
	names := loginTokenNames(hostname)
	for i, name := range names {
		req.TokenName = name
		var resp api.CreateTokenResponse
		err := c.post(ctx, "/api/v1/auth/token", req, &resp)
		if err == nil {
			return &resp, nil
		}
		if i > 0 && isHubCode(err, api.CodeRateLimited) {
			return nil, fmt.Errorf("%w (each taken token name costs a login attempt, and %s was taken: "+
				"revoke old hubctl tokens with hubctl token revoke or in the portal)", err, names[0])
		}
		if !isHubCode(err, api.CodeConflict) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("you already have API tokens named %s to %s: revoke the old ones in the portal "+
		"(or with hubctl token revoke after logging in elsewhere), then log in again", names[0], names[len(names)-1])
}

// loginError explains the login failures a user can act on.
func loginError(err error, username string) error {
	switch {
	case isHubCode(err, api.CodeInvalidCredentials):
		return errors.New("login failed: wrong username or password")
	case isHubCode(err, api.CodePasswordChangeRequired):
		return fmt.Errorf("you must change your password before hubctl can log in: run "+
			"hubctl user passwd --username %s (with the same --hub and --ca-file), or change it in the portal; "+
			"then run hubctl login again", api.NormalizeUsername(username))
	}
	return err
}

func (a *app) newLogoutCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Revoke hubctl's saved API token and delete the saved login",
		Long: "Revoke the API token that hubctl login saved (DELETE /api/v1/tokens/{id}) and delete\n" +
			"the config file. Kubeconfigs written with that token stop working.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := a.resolve()
			if err != nil {
				return err
			}
			if s.cfg.Token == "" {
				return fmt.Errorf("not logged in: no saved login in %s", s.cfgPath)
			}
			if !s.savedHub {
				return fmt.Errorf("the saved login is for %s, not %s: drop --hub / HUB_URL to log out of it", s.cfg.Hub, s.conn.hub)
			}
			c, err := s.conn.newClient(s.cfg.Token)
			if err != nil {
				return err
			}
			revoked, err := revokeSavedToken(ctxOf(cmd), c, s.cfg)
			if err != nil {
				return fmt.Errorf("revoke the saved token (the login is kept, so you can retry): %w", err)
			}
			if err := deleteConfig(s.cfgPath); err != nil {
				return err
			}
			if revoked {
				printf(cmd.OutOrStdout(), "Logged out of %s: token %q revoked.\n", s.cfg.Hub, s.cfg.TokenName)
			} else {
				printf(cmd.OutOrStdout(), "Logged out of %s: token %q was already expired or revoked.\n", s.cfg.Hub, s.cfg.TokenName)
			}
			return nil
		},
	}
}

// revokeSavedToken revokes the token hubctl login saved. It reports false,
// with no error, when the hub no longer accepts or knows the token.
func revokeSavedToken(ctx context.Context, c *Client, cfg Config) (bool, error) {
	id := cfg.TokenID
	if id == "" { // older config: find the token by its display prefix
		var toks []api.APIToken
		err := c.get(ctx, "/api/v1/tokens", &toks)
		if isHubStatus(err, 401) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		prefix := tokenPrefix(cfg.Token)
		for _, t := range toks {
			if prefix != "" && t.Prefix == prefix {
				id = t.ID
			}
		}
		if id == "" {
			return false, nil
		}
	}
	err := c.del(ctx, "/api/v1/tokens/"+url.PathEscape(id))
	if isHubStatus(err, 401) || isHubStatus(err, 404) {
		return false, nil
	}
	return err == nil, err
}

// tokenPrefix is the display prefix the hub stores for a token: the first 12
// characters after "hub_pat_" (doc 10 §7).
func tokenPrefix(secret string) string {
	rest, ok := strings.CutPrefix(secret, "hub_pat_")
	if !ok || len(rest) < 12 {
		return ""
	}
	return rest[:12]
}

func (a *app) newWhoamiCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "whoami",
		Short: "Show the signed-in user",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, s, err := a.client()
			if err != nil {
				return err
			}
			var u api.User
			if err := c.get(ctxOf(cmd), "/api/v1/auth/me", &u); err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), u)
			}
			t := newTable(cmd.OutOrStdout(), "Hub:", s.conn.hub)
			t.row("Username:", u.Username)
			t.row("Provider:", u.ProviderID)
			t.row("Role:", string(u.Role))
			if u.DisplayName != "" {
				t.row("Display name:", u.DisplayName)
			}
			if u.Email != "" {
				t.row("Email:", u.Email)
			}
			if u.MustChangePassword {
				t.row("Password change required:", "yes (run hubctl user passwd)")
			}
			return t.flush()
		},
	}
}
