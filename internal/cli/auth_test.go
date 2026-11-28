package cli

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-api/api"
)

func TestLoginSavesTokenAndConfig(t *testing.T) {
	h := newFakeHub(t)
	admin := h.addUser("admin", api.RoleAdmin)
	te := newTestEnv(t)

	res := te.login(t, h, admin)
	require.Contains(t, res.stdout, "Logged in to "+h.srv.URL+" as admin")
	require.Contains(t, res.stdout, `"hubctl@testhost"`)

	cfg := te.config(t)
	require.Equal(t, h.srv.URL, cfg.Hub)
	require.Equal(t, h.caFile, cfg.CAFile)
	require.Equal(t, "local", cfg.Provider)
	require.Equal(t, "admin", cfg.Username)
	require.Equal(t, "hubctl@testhost", cfg.TokenName)
	require.True(t, strings.HasPrefix(cfg.Token, "hub_pat_"))
	require.NotEmpty(t, cfg.TokenID)
	require.Equal(t, []string{"hubctl@testhost"}, h.tokenNames(admin))

	// Secrets are never printed: not the password, not the token.
	require.NotContains(t, res.all(), admin.password)
	require.NotContains(t, res.all(), cfg.Token)

	// The config holds a token: mode 0600, in a 0700 directory.
	st, err := os.Stat(te.ConfigPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	dir, err := os.Stat(strings.TrimSuffix(te.ConfigPath, "/config.json"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), dir.Mode().Perm())

	// Later commands use the saved hub, CA and token.
	who := te.run("", "whoami")
	require.Equal(t, 0, who.code, who.all())
	require.Contains(t, who.stdout, "admin")
	require.Contains(t, who.stdout, h.srv.URL)
	require.NotContains(t, who.all(), cfg.Token)
}

func TestLoginPromptsWithoutEcho(t *testing.T) {
	h := newFakeHub(t)
	u := h.addUser("alice", api.RoleViewer)
	te := newTestEnv(t)
	te.passwords = []string{u.password}

	// Username from a visible prompt on stdin, password from the hidden prompt.
	res := te.run("Alice\n", "login", "--hub", h.srv.URL, "--ca-file", h.caFile)
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, []string{"Password: "}, te.prompts)
	require.Contains(t, res.stderr, "Username: ")
	require.NotContains(t, res.all(), u.password)
	require.Equal(t, "alice", te.config(t).Username)
}

func TestLoginWithoutTerminalNeedsPasswordStdin(t *testing.T) {
	h := newFakeHub(t)
	h.addUser("alice", api.RoleViewer)
	te := newTestEnv(t)

	res := te.run("", "login", "--hub", h.srv.URL, "--ca-file", h.caFile, "--username", "alice")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "--password-stdin")

	res = te.run("x\n", "login", "--hub", h.srv.URL, "--ca-file", h.caFile, "--password-stdin")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "--password-stdin needs --username")
}

func TestLoginRetriesTakenTokenNames(t *testing.T) {
	h := newFakeHub(t)
	u := h.addUser("admin", api.RoleAdmin)
	h.addToken(u, "hubctl@testhost")
	h.addToken(u, "hubctl@testhost-2")
	te := newTestEnv(t)

	te.login(t, h, u)
	require.Equal(t, "hubctl@testhost-3", te.config(t).TokenName)

	// All names taken: a clear error, nothing saved.
	h.addToken(u, "hubctl@testhost-4")
	h.addToken(u, "hubctl@testhost-5")
	te2 := newTestEnv(t)
	res := te2.run(u.password+"\n", "login", "--hub", h.srv.URL, "--ca-file", h.caFile, "--username", "admin", "--password-stdin")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "hubctl@testhost to hubctl@testhost-5")
	require.NoFileExists(t, te2.ConfigPath)
}

func TestLoginRateLimitedWhileRetrying(t *testing.T) {
	h := newFakeHub(t)
	u := h.addUser("admin", api.RoleAdmin)
	h.addToken(u, "hubctl@testhost")
	// The first attempt gets 409; then the hub starts rate limiting.
	calls := 0
	h.beforeToken = func() {
		calls++
		h.rateLimited = calls > 1
	}
	te := newTestEnv(t)
	res := te.run(u.password+"\n", "login", "--hub", h.srv.URL, "--ca-file", h.caFile, "--username", "admin", "--password-stdin")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "try again in 42 seconds")
	require.Contains(t, res.stderr, "each taken token name costs a login attempt")
}

func TestLoginTokenNames(t *testing.T) {
	names := loginTokenNames("my host\n")
	require.Equal(t, []string{"hubctl@myhost", "hubctl@myhost-2", "hubctl@myhost-3", "hubctl@myhost-4", "hubctl@myhost-5"}, names)
	require.Equal(t, "hubctl@unknown", loginTokenNames("")[0])
	long := loginTokenNames(strings.Repeat("h", 100))
	for _, n := range long {
		require.NoError(t, api.CreateTokenRequest{Name: n}.Validate())
	}
}

func TestLoginFailures(t *testing.T) {
	tests := []struct {
		name  string
		setup func(h *fakeHub, u *fakeUser)
		pass  func(u *fakeUser) string
		want  []string
	}{
		{
			name: "wrong password",
			pass: func(*fakeUser) string { return "not-the-password" },
			want: []string{"wrong username or password"},
		},
		{
			name:  "rate limited",
			setup: func(h *fakeHub, _ *fakeUser) { h.rateLimited = true },
			want:  []string{"rate limiting", "try again in 42 seconds"},
		},
		{
			name:  "must change password",
			setup: func(_ *fakeHub, u *fakeUser) { u.MustChangePassword = true },
			want:  []string{"change your password", "hubctl user passwd --username bob", "portal"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeHub(t)
			u := h.addUser("bob", api.RoleViewer)
			if tc.setup != nil {
				tc.setup(h, u)
			}
			pass := u.password
			if tc.pass != nil {
				pass = tc.pass(u)
			}
			te := newTestEnv(t)
			res := te.run(pass+"\n", "login", "--hub", h.srv.URL, "--ca-file", h.caFile, "--username", "bob", "--password-stdin")
			require.Equal(t, 1, res.code)
			for _, w := range tc.want {
				require.Contains(t, res.stderr, w)
			}
			require.NotContains(t, res.all(), pass)
			require.NoFileExists(t, te.ConfigPath)
		})
	}
}

func TestLoginProviders(t *testing.T) {
	h := newFakeHub(t)
	u := h.addUser("bob", api.RoleViewer)
	h.providers = append(h.providers, api.ProviderInfo{ID: "corp-ad", Type: "ldap", DisplayName: "Corporate AD"})
	te := newTestEnv(t)

	res := te.run(u.password+"\n", "login", "--hub", h.srv.URL, "--ca-file", h.caFile, "--username", "bob", "--password-stdin")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "--provider")
	require.Contains(t, res.stderr, "corp-ad (Corporate AD)")

	te.login(t, h, u, "--provider", "local")
	require.Equal(t, "local", te.config(t).Provider)
}

func TestLoginUntrustedCAPointsToCAFile(t *testing.T) {
	h := newFakeHub(t)
	u := h.addUser("bob", api.RoleViewer)
	te := newTestEnv(t)

	res := te.run(u.password+"\n", "login", "--hub", h.srv.URL, "--username", "bob", "--password-stdin")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "--ca-file")
	require.Contains(t, res.stderr, "never skips certificate verification")

	// HUB_CA_FILE works like --ca-file, and login saves it.
	te.vars["HUB_CA_FILE"] = h.caFile
	res = te.run(u.password+"\n", "login", "--hub", h.srv.URL, "--username", "bob", "--password-stdin")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, h.caFile, te.config(t).CAFile)
}

func TestHubURLMustBeHTTPS(t *testing.T) {
	te := newTestEnv(t)
	res := te.run("x\n", "login", "--hub", "http://localhost:8080", "--username", "a", "--password-stdin")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "https://")
	require.Empty(t, res.stdout)
}

func TestLogoutRevokesToken(t *testing.T) {
	h := newFakeHub(t)
	u := h.addUser("admin", api.RoleAdmin)
	te := newTestEnv(t)
	te.login(t, h, u)
	saved := te.config(t).Token

	res := te.run("", "logout")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "revoked")
	require.Empty(t, h.tokenNames(u))
	require.NoFileExists(t, te.ConfigPath)
	require.NotContains(t, res.all(), saved)

	// Logged out: commands say so.
	res = te.run("", "whoami")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "not logged in: run hubctl login")
	res = te.run("", "logout")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "not logged in")
}

func TestLogoutWithRevokedTokenStillClearsConfig(t *testing.T) {
	h := newFakeHub(t)
	u := h.addUser("admin", api.RoleAdmin)
	te := newTestEnv(t)
	te.login(t, h, u)
	h.mu.Lock()
	h.tokens = nil // revoked elsewhere, e.g. in the portal
	h.mu.Unlock()

	res := te.run("", "logout")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "already expired or revoked")
	require.NoFileExists(t, te.ConfigPath)
}

func TestLogoutFindsTokenByPrefix(t *testing.T) {
	h := newFakeHub(t)
	u := h.addUser("admin", api.RoleAdmin)
	tok := h.addToken(u, "older-hubctl")
	te := newTestEnv(t)
	require.NoError(t, saveConfig(te.ConfigPath, Config{Hub: h.srv.URL, CAFile: h.caFile, Token: tok.secret, TokenName: tok.Name}))

	res := te.run("", "logout")
	require.Equal(t, 0, res.code, res.all())
	require.Empty(t, h.tokenNames(u))
}

func TestCredentialPrecedence(t *testing.T) {
	h := newFakeHub(t)
	u := h.addUser("admin", api.RoleAdmin)
	other := h.addUser("ci", api.RoleViewer)
	otherTok := h.addToken(other, "ci")
	te := newTestEnv(t)
	te.login(t, h, u)

	// HUB_TOKEN beats the saved token.
	te.vars["HUB_TOKEN"] = otherTok.secret
	res := te.run("", "whoami", "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, `"username": "ci"`)

	// --token beats HUB_TOKEN.
	res = te.run("", "whoami", "-o", "json", "--token", te.config(t).Token)
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, `"username": "admin"`)
}

func TestSavedTokenNeverSentToAnotherHub(t *testing.T) {
	h := newFakeHub(t)
	u := h.addUser("admin", api.RoleAdmin)
	other := newFakeHub(t)
	te := newTestEnv(t)
	te.login(t, h, u)
	saved := te.config(t).Token

	res := te.run("", "cluster", "list", "--hub", other.srv.URL, "--ca-file", other.caFile)
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "not logged in")
	require.NotContains(t, other.bearerSeen, saved)
}

func TestInvalidOutputFormat(t *testing.T) {
	te := newTestEnv(t)
	res := te.run("", "version", "-o", "yaml")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "--output must be table or json")
}
