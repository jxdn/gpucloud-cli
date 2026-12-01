package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jxdn/gpucloud-api/api"
)

func (a *app) newUserCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "user",
		Short: "Manage users (admin) and change your own password",
	}
	cmd.AddCommand(
		a.newUserListCmd(),
		a.newUserCreateCmd(),
		a.newUserUpdateCmd(),
		a.newUserSetRoleCmd(),
		a.newUserEnableCmd("disable", true),
		a.newUserEnableCmd("enable", false),
		a.newUserResetPasswordCmd(),
		a.newUserDeleteCmd(),
		a.newUserPasswdCmd(),
	)
	return cmd
}

func (a *app) newUserListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List users (admin)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			var us []api.User
			if err := c.get(ctxOf(cmd), "/api/v1/users", &us); err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), us)
			}
			t := newTable(cmd.OutOrStdout(), "ID", "USERNAME", "PROVIDER", "ROLE", "DISABLED", "MUST CHANGE PASSWORD", "LAST LOGIN")
			for _, u := range us {
				t.row(u.ID, u.Username, u.ProviderID, string(u.Role), yesNo(u.Disabled), yesNo(u.MustChangePassword), fmtTimePtr(u.LastLoginAt, "-"))
			}
			return t.flush()
		},
	}
}

func (a *app) newUserCreateCmd() *cobra.Command {
	var role, displayName, email string
	var passwordStdin bool
	cmd := &cobra.Command{
		Use:     "create <username> --role admin|operator|user|viewer",
		Aliases: []string{"add"},
		Short:   "Create a local user (admin); prints the temporary password once",
		Long: "Create a local user. The hub generates a temporary password (or takes one from\n" +
			"--password-stdin) that the user must change at first login. A generated password\n" +
			"is printed to stdout once; pass it to the user over a safe channel.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req := api.CreateUserRequest{
				Username: api.NormalizeUsername(args[0]), Role: api.Role(role),
				DisplayName: displayName, Email: email,
			}
			if err := req.Validate(); err != nil {
				return err
			}
			if passwordStdin {
				p, err := a.readSecret(newLineReader(cmd.InOrStdin()), true, "", "temporary password")
				if err != nil {
					return err
				}
				req.TemporaryPassword = p
			}
			c, _, err := a.client()
			if err != nil {
				return err
			}
			var resp api.CreateUserResponse
			if err := c.post(ctxOf(cmd), "/api/v1/users", req, &resp); err != nil {
				return err
			}
			if passwordStdin {
				resp.TemporaryPassword = "" // the caller chose it; never echo it
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), resp)
			}
			printf(cmd.ErrOrStderr(), "Created %s user %s (%s); they must change the password at first login.\n",
				resp.User.Role, resp.User.Username, resp.User.ID)
			if resp.TemporaryPassword != "" {
				printf(cmd.ErrOrStderr(), "Temporary password (shown once):\n")
				printf(cmd.OutOrStdout(), "%s\n", resp.TemporaryPassword)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&role, "role", "", "admin, operator, user or viewer (required); user: calls models and runs apps, sees no infrastructure")
	f.StringVar(&displayName, "display-name", "", "display name")
	f.StringVar(&email, "email", "", "email address")
	f.BoolVar(&passwordStdin, "password-stdin", false, "read the temporary password from the first line of stdin instead of generating one")
	_ = cmd.MarkFlagRequired("role")
	return cmd
}

func (a *app) newUserUpdateCmd() *cobra.Command {
	var role, billingCode string
	var disabled bool
	cmd := &cobra.Command{
		Use:   "update <user> [--role r] [--disabled=true|false] [--billing-code c]",
		Short: "Change a user's role, disabled flag or billing code (admin)",
		Long: "Change a user's role, disabled flag and/or billing code. <user> is a user ID or\n" +
			"a username. A role change or disabling signs the user out of their browser\n" +
			"sessions. The billing code (a cost centre or grant, up to 64 characters) goes on\n" +
			"statements and exports; --billing-code \"\" clears it.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var req api.UpdateUserRequest
			if cmd.Flags().Changed("role") {
				r := api.Role(role)
				req.Role = &r
			}
			if cmd.Flags().Changed("disabled") {
				req.Disabled = &disabled
			}
			if cmd.Flags().Changed("billing-code") {
				req.BillingCode = &billingCode
			}
			return a.updateUser(cmd, args[0], req)
		},
	}
	cmd.Flags().StringVar(&role, "role", "", "new role: admin, operator, user or viewer")
	cmd.Flags().BoolVar(&disabled, "disabled", false, "disable (true) or enable (false) the user")
	cmd.Flags().StringVar(&billingCode, "billing-code", "", "billing code for statements; empty clears it")
	return cmd
}

func (a *app) newUserSetRoleCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "set-role <user> <role>",
		Short: "Change a user's role (admin)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r := api.Role(args[1])
			return a.updateUser(cmd, args[0], api.UpdateUserRequest{Role: &r})
		},
	}
}

func (a *app) newUserEnableCmd(verb string, disable bool) *cobra.Command {
	return &cobra.Command{
		Use:   verb + " <user>",
		Short: strings.ToUpper(verb[:1]) + verb[1:] + " a user (admin)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.updateUser(cmd, args[0], api.UpdateUserRequest{Disabled: &disable})
		},
	}
}

// updateUser sends PATCH /api/v1/users/{id} and prints the result.
func (a *app) updateUser(cmd *cobra.Command, arg string, req api.UpdateUserRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}
	c, _, err := a.client()
	if err != nil {
		return err
	}
	ctx := ctxOf(cmd)
	u, err := resolveUser(ctx, c, arg)
	if err != nil {
		return err
	}
	var out api.User
	if err := c.patch(ctx, "/api/v1/users/"+url.PathEscape(u.ID), req, &out); err != nil {
		return err
	}
	if a.output == "json" {
		return printJSON(cmd.OutOrStdout(), out)
	}
	state := "enabled"
	if out.Disabled {
		state = "disabled"
	}
	printf(cmd.OutOrStdout(), "User %s (%s): role %s, %s.\n", out.Username, out.ID, out.Role, state)
	return nil
}

func (a *app) newUserResetPasswordCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "reset-password <user>",
		Short: "Give a local user a new temporary password (admin); printed once",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			ctx := ctxOf(cmd)
			u, err := resolveUser(ctx, c, args[0])
			if err != nil {
				return err
			}
			var resp api.ResetPasswordResponse
			if err := c.post(ctx, "/api/v1/users/"+url.PathEscape(u.ID)+"/reset-password", nil, &resp); err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), resp)
			}
			printf(cmd.ErrOrStderr(), "Reset the password of %s (%s); they must change it at next login.\nTemporary password (shown once):\n", u.Username, u.ID)
			printf(cmd.OutOrStdout(), "%s\n", resp.TemporaryPassword)
			return nil
		},
	}
}

func (a *app) newUserDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "delete <user>",
		Short: "Delete a user with their sessions and tokens (admin)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			ctx := ctxOf(cmd)
			u, err := resolveUser(ctx, c, args[0])
			if err != nil {
				return err
			}
			if err := c.del(ctx, "/api/v1/users/"+url.PathEscape(u.ID)); err != nil {
				return err
			}
			printf(cmd.OutOrStdout(), "User %s (%s) deleted.\n", u.Username, u.ID)
			return nil
		},
	}
}

// resolveUser finds a user by ID, else by username (GET /api/v1/users).
func resolveUser(ctx context.Context, c *Client, arg string) (api.User, error) {
	var us []api.User
	if err := c.get(ctx, "/api/v1/users", &us); err != nil {
		return api.User{}, err
	}
	for _, u := range us {
		if u.ID == arg {
			return u, nil
		}
	}
	name := api.NormalizeUsername(arg)
	var found []api.User
	for _, u := range us {
		if u.Username == name {
			found = append(found, u)
		}
	}
	switch len(found) {
	case 0:
		return api.User{}, fmt.Errorf("no user with ID or username %q", arg)
	case 1:
		return found[0], nil
	}
	ids := make([]string, len(found))
	for i, u := range found {
		ids[i] = u.ID + " (" + u.ProviderID + ")"
	}
	return api.User{}, fmt.Errorf("several users are named %q, use the ID: %s", arg, strings.Join(ids, ", "))
}

func (a *app) newUserPasswdCmd() *cobra.Command {
	var username string
	var passwordStdin bool
	cmd := &cobra.Command{
		Use:   "passwd",
		Short: "Change your own password (local users)",
		Long: "Change your own password. The hub only accepts password changes from a browser\n" +
			"session, so hubctl signs in with your current password (POST /api/v1/auth/login,\n" +
			"cookie kept in memory only), changes the password with the hub's Origin, and signs\n" +
			"out again. Your other browser sessions end; API tokens keep working.\n\n" +
			"It needs no saved login, so it also works when the hub requires a password change\n" +
			"before hubctl login. With --password-stdin, stdin holds two lines: the current\n" +
			"password, then the new one.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := a.resolve()
			if err != nil {
				return err
			}
			ctx := ctxOf(cmd)
			lines := newLineReader(cmd.InOrStdin())
			if username == "" {
				username = a.currentUsername(ctx, s)
			}
			if username == "" {
				if passwordStdin {
					return errors.New("--password-stdin needs --username when not logged in")
				}
				if username, err = promptLine(lines, cmd.ErrOrStderr(), "Username: ", "username"); err != nil {
					return err
				}
			}
			current, err := a.readSecret(lines, passwordStdin, "Current password: ", "current password")
			if err != nil {
				return err
			}
			next, err := a.readSecret(lines, passwordStdin, "New password: ", "new password")
			if err != nil {
				return err
			}
			if !passwordStdin {
				again, err := a.readSecret(lines, false, "New password again: ", "new password")
				if err != nil {
					return err
				}
				if again != next {
					return errors.New("the new passwords don't match")
				}
			}
			if err := changePassword(ctx, s.conn, username, current, next); err != nil {
				return err
			}
			printf(cmd.OutOrStdout(), "Password changed for %s. Your other browser sessions were signed out.\n", api.NormalizeUsername(username))
			if s.token == "" {
				printf(cmd.OutOrStdout(), "Now run hubctl login.\n")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&username, "username", "", "your username (default: the logged-in user, else prompt)")
	cmd.Flags().BoolVar(&passwordStdin, "password-stdin", false, "read the current and the new password from the first two lines of stdin")
	return cmd
}

// currentUsername is the logged-in user's name, or "" when there is no
// usable token. GET /auth/me is allowed even before a forced password change.
func (a *app) currentUsername(ctx context.Context, s *settings) string {
	if s.token == "" {
		return ""
	}
	c, err := s.conn.newClient(s.token)
	if err != nil {
		return ""
	}
	var u api.User
	if c.get(ctx, "/api/v1/auth/me", &u) != nil || u.ProviderID != api.ProviderLocal {
		return ""
	}
	return u.Username
}

// changePassword signs in with a throwaway session, changes the password and
// signs out (doc 10 §11: POST /auth/password needs a session; tokens get 403).
// The session's unsafe requests carry the hub's Origin for the CSRF check
// (doc 10 §6); the hub's public URL is the --hub URL.
func changePassword(ctx context.Context, conn connection, username, current, next string) error {
	c, err := conn.newSessionClient()
	if err != nil {
		return err
	}
	login := api.LoginRequest{Provider: api.ProviderLocal, Username: username, Password: current}
	if err := c.post(ctx, "/api/v1/auth/login", login, &api.LoginResponse{}); err != nil {
		if isHubCode(err, api.CodeInvalidCredentials) {
			return errors.New("wrong username or current password")
		}
		return err
	}
	origin := http.Header{"Origin": {hubOrigin(conn.hub)}}
	defer func() { // end the throwaway session even if the change failed
		_ = c.do(context.WithoutCancel(ctx), http.MethodPost, "/api/v1/auth/logout", nil, nil, origin)
	}()
	req := api.ChangePasswordRequest{CurrentPassword: current, NewPassword: next}
	if err := c.do(ctx, http.MethodPost, "/api/v1/auth/password", req, nil, origin); err != nil {
		if isHubCode(err, api.CodeInvalidCredentials) {
			return errors.New("wrong current password")
		}
		return fmt.Errorf("change password: %w", err)
	}
	return nil
}
