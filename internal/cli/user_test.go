package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-api/api"
)

func TestTokenCommands(t *testing.T) {
	h := newFakeHub(t)
	u := h.addUser("admin", api.RoleAdmin)
	te := newTestEnv(t)
	te.login(t, h, u)
	h.addToken(h.addUser("alice", api.RoleViewer), "alice-laptop")

	res := te.run("", "token", "list")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "hubctl@testhost")
	require.NotContains(t, res.stdout, "alice-laptop")

	res = te.run("", "token", "list", "--all")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "alice-laptop")
	require.Contains(t, res.stdout, "USER")

	// The secret is printed exactly once, on stdout alone.
	res = te.run("", "token", "create", "ci", "--expires", "48h")
	require.Equal(t, 0, res.code, res.all())
	secret := strings.TrimSpace(res.stdout)
	require.True(t, strings.HasPrefix(secret, "hub_pat_"), res.stdout)
	require.Equal(t, 1, strings.Count(res.all(), secret))
	require.Contains(t, res.stderr, "only time the secret is shown")

	res = te.run("", "token", "create", "ci2", "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	var created api.CreateTokenResponse
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &created))
	require.Equal(t, "ci2", created.Token.Name)
	require.Equal(t, 1, strings.Count(res.all(), created.Secret))

	// Client-side validation and the hub's conflict.
	res = te.run("", "token", "create", "bad", "--expires", "forever")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "expiresIn")
	res = te.run("", "token", "create", "ci")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "already have a token")

	// Revoke by name, then by ID.
	res = te.run("", "token", "revoke", "ci")
	require.Equal(t, 0, res.code, res.all())
	res = te.run("", "token", "revoke", created.Token.ID)
	require.Equal(t, 0, res.code, res.all())
	require.ElementsMatch(t, []string{"hubctl@testhost"}, h.tokenNames(u))

	// Revoking hubctl's own token warns.
	res = te.run("", "token", "revoke", "hubctl@testhost")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stderr, "run hubctl login again")

	res = te.run("", "token", "list")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "run hubctl login")
}

func TestUserCommands(t *testing.T) {
	h := newFakeHub(t)
	admin := h.addUser("admin", api.RoleAdmin)
	te := newTestEnv(t)
	te.login(t, h, admin)

	res := te.run("", "user", "create", "Carol", "--role", "operator", "--email", "carol@example.com")
	require.Equal(t, 0, res.code, res.all())
	h.mu.Lock()
	carol := h.userByName("carol")
	h.mu.Unlock()
	require.NotNil(t, carol)
	require.Equal(t, api.RoleOperator, carol.Role)
	// The temporary password is printed once, on stdout.
	require.Equal(t, carol.password, strings.TrimSpace(res.stdout))
	require.Equal(t, 1, strings.Count(res.all(), carol.password))

	// A chosen temporary password is never echoed.
	res = te.run("chosen-temp-password-1\n", "user", "add", "dave", "--role", "viewer", "--password-stdin")
	require.Equal(t, 0, res.code, res.all())
	require.NotContains(t, res.all(), "chosen-temp-password-1")

	res = te.run("", "user", "create", "erin", "--role", "boss")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "role")

	res = te.run("", "user", "list")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "carol")
	require.Contains(t, res.stdout, "dave")

	res = te.run("", "user", "update", "carol", "--role", "viewer")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, api.RoleViewer, carol.Role)

	res = te.run("", "user", "set-role", carol.ID, "admin")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, api.RoleAdmin, carol.Role)

	res = te.run("", "user", "disable", "carol")
	require.Equal(t, 0, res.code, res.all())
	require.True(t, carol.Disabled)
	require.Contains(t, res.stdout, "disabled")

	res = te.run("", "user", "enable", "carol", "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	require.False(t, carol.Disabled)

	res = te.run("", "user", "update", "carol")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "nothing to update")

	// The hub's last-admin guard comes through.
	res = te.run("", "user", "set-role", "admin", "viewer")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "last_admin")

	old := carol.password
	res = te.run("", "user", "reset-password", "carol")
	require.Equal(t, 0, res.code, res.all())
	require.NotEqual(t, old, carol.password)
	require.Equal(t, carol.password, strings.TrimSpace(res.stdout))

	res = te.run("", "user", "delete", "carol")
	require.Equal(t, 0, res.code, res.all())
	res = te.run("", "user", "delete", "carol")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, `no user with ID or username "carol"`)
}

func TestUserCommandsNeedAdmin(t *testing.T) {
	h := newFakeHub(t)
	u := h.addUser("viewer1", api.RoleViewer)
	te := newTestEnv(t)
	te.login(t, h, u)

	res := te.run("", "user", "list")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "admin role")
}

func TestResolveUserAmbiguous(t *testing.T) {
	h := newFakeHub(t)
	admin := h.addUser("admin", api.RoleAdmin)
	h.addUser("sam", api.RoleViewer)
	ldap := h.addUser("sam", api.RoleViewer)
	ldap.ProviderID = "corp-ad"
	te := newTestEnv(t)
	te.login(t, h, admin)

	res := te.run("", "user", "disable", "sam")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "several users")
	require.Contains(t, res.stderr, ldap.ID)

	res = te.run("", "user", "disable", ldap.ID)
	require.Equal(t, 0, res.code, res.all())
}

func TestUserPasswdForcedChangeThenLogin(t *testing.T) {
	h := newFakeHub(t)
	u := h.addUser("bob", api.RoleOperator)
	u.MustChangePassword = true
	te := newTestEnv(t)
	oldPass, newPass := u.password, "new-"+u.password

	// No saved login, so the hub and CA come from flags.
	res := te.run(oldPass+"\n"+newPass+"\n", "user", "passwd",
		"--hub", h.srv.URL, "--ca-file", h.caFile, "--username", "bob", "--password-stdin")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "Password changed for bob")
	require.Contains(t, res.stdout, "hubctl login")
	require.NotContains(t, res.all(), oldPass)
	require.NotContains(t, res.all(), newPass)

	require.Equal(t, newPass, u.password)
	require.False(t, u.MustChangePassword)
	// Password change and logout both sent the hub's origin; the session ended.
	require.Equal(t, []string{h.srv.URL, h.srv.URL}, h.passwordOrigins)
	require.Equal(t, 1, h.logouts)
	require.Empty(t, h.sessions)

	u.password = newPass
	te.login(t, h, u)
}

func TestUserPasswdPrompts(t *testing.T) {
	h := newFakeHub(t)
	u := h.addUser("bob", api.RoleOperator)
	te := newTestEnv(t)
	te.login(t, h, u)
	newPass := "new-" + u.password

	// Mismatched confirmation: nothing is sent.
	te.passwords = []string{u.password, newPass, newPass + "x"}
	res := te.run("", "user", "passwd")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "don't match")
	require.Empty(t, h.passwordOrigins)

	// The username comes from the saved login.
	te.passwords = []string{u.password, newPass, newPass}
	te.prompts = nil
	res = te.run("", "user", "passwd")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, []string{"Current password: ", "New password: ", "New password again: "}, te.prompts)
	require.Equal(t, newPass, u.password)
	require.NotContains(t, res.stdout, "Now run hubctl login")
}

func TestUserPasswdErrors(t *testing.T) {
	h := newFakeHub(t)
	u := h.addUser("bob", api.RoleOperator)
	te := newTestEnv(t)
	base := []string{"user", "passwd", "--hub", h.srv.URL, "--ca-file", h.caFile, "--username", "bob", "--password-stdin"}

	res := te.run("wrong-password\nwhatever-new-password\n", base...)
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "wrong username or current password")

	// The hub's password policy message comes through; the session still ends.
	res = te.run(u.password+"\nshort\n", base...)
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "at least 12 characters")
	require.Equal(t, 1, h.logouts)

	res = te.run(u.password+"\n", base...)
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "new password from stdin: no input")
}
