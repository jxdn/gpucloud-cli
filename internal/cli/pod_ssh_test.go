package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

const testPubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGq0dMbq0bW6nV8yv6gH8m8bKqk3b5Jm9oZ0bqE1cX9a me@laptop\n"

// sshEnv logs in a user with a Jupyter pod "alpha" (template user jovyan),
// a home with ~/.ssh/id_ed25519.pub and a recording ssh.
func sshEnv(t *testing.T) (*fakeHub, *testEnv, api.Pod, *[]string) {
	t.Helper()
	h, te := loggedInUser(t)
	seedPodCatalog(h)
	h.mu.Lock()
	h.templates[0].User = "jovyan"
	h.mu.Unlock()
	p := h.addPod("alpha", api.PodRunning, api.PodPort{Port: 8888})
	h.mu.Lock()
	h.pods[len(h.pods)-1].Template = "jupyter-pytorch"
	h.mu.Unlock()
	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".ssh"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".ssh", "id_ed25519.pub"), []byte(testPubKey), 0o600))
	te.HomeDir = func() (string, error) { return home, nil }
	te.Executable = func() (string, error) { return "/opt/my tools/hubctl", nil }
	var got []string
	te.RunSSH = func(args []string, _ io.Reader, _, _ io.Writer) (int, error) {
		got = args
		return 7, nil
	}
	return h, te, p, &got
}

func TestPodSSH(t *testing.T) {
	h, te, p, got := sshEnv(t)
	res := te.run("", "pod", "ssh", "alpha", "--", "echo", "ok")
	require.Equal(t, 7, res.code, "ssh's exit code: %s", res.all())

	h.mu.Lock()
	script := string(h.execInput)
	query := h.execQuery
	h.mu.Unlock()
	require.Equal(t, "tty=false", query, "a piped exec")
	require.Contains(t, script, "k='ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGq0dMbq0bW6nV8yv6gH8m8bKqk3b5Jm9oZ0bqE1cX9a hubctl'")
	require.NotContains(t, script, "me@laptop", "the comment is dropped")
	require.Contains(t, script, "/hub/bin/start-sshd")

	alias := "hubctl-" + p.ID
	pc := "'/opt/my tools/hubctl' --hub " + h.srv.URL + " --ca-file " + h.caFile + " pod ssh-proxy " + p.ID
	require.Equal(t, []string{"-o", "ProxyCommand=" + pc, "-o", "HostKeyAlias=" + alias, "-l", "jovyan", alias, "echo", "ok"}, *got)
	require.NotContains(t, strings.Join(*got, " "), "hub_pat", "no token in the command line")

	// -i and --user.
	key := filepath.Join(t.TempDir(), "work")
	require.NoError(t, os.WriteFile(key+".pub", []byte("ecdsa-sha2-nistp256 AAAAE2VjZHNh\n"), 0o600))
	res = te.run("", "pod", "ssh", p.ID, "-i", key, "--user", "root")
	require.Equal(t, 7, res.code, res.all())
	require.Equal(t, []string{"-l", "root", "-i", key, "-o", "IdentitiesOnly=yes", alias}, (*got)[4:])
}

func TestPodSSHErrors(t *testing.T) {
	h, te, _, got := sshEnv(t)

	res := te.run("", "pod", "ssh", "alpha", "beta")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "put ssh arguments after --")

	h.addPod("asleep", api.PodStopped)
	res = te.run("", "pod", "ssh", "asleep")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "start the pod first")

	// A custom image: no known user.
	h.mu.Lock()
	h.pods[0].Template = "custom"
	h.mu.Unlock()
	res = te.run("", "pod", "ssh", "alpha")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "give it with --user")

	// The pod has no SSH server (the push script exits 3).
	h.mu.Lock()
	h.execExitReason = "process exited with code 3"
	h.mu.Unlock()
	res = te.run("", "pod", "ssh", "alpha", "--user", "root")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "has no SSH server: the hub needs HUB_POD_TOOLS_IMAGE")
	h.mu.Lock()
	h.execExitReason = "process exited with code 4"
	h.mu.Unlock()
	res = te.run("", "pod", "ssh", "alpha", "--user", "root")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "could not add the SSH key")
	require.Contains(t, res.stderr, "bye", "the shell's output is shown on failure")
	require.Nil(t, *got, "ssh never ran")

	// No key, a bad key.
	te.HomeDir = func() (string, error) { return t.TempDir(), nil }
	res = te.run("", "pod", "ssh", "alpha")
	require.Contains(t, res.stderr, "make one with ssh-keygen")
	bad := filepath.Join(t.TempDir(), "k")
	require.NoError(t, os.WriteFile(bad+".pub", []byte("ssh-ed25519 'x;rm -rf /'\n"), 0o600))
	res = te.run("", "pod", "ssh", "alpha", "-i", bad)
	require.Contains(t, res.stderr, "not valid base64")
	res = te.run("", "pod", "ssh", "alpha", "-i", filepath.Join(t.TempDir(), "missing"))
	require.Contains(t, res.stderr, "cannot read the public key")
}

func TestPodSSHConfig(t *testing.T) {
	h, te, p, _ := sshEnv(t)
	res := te.run("", "pod", "ssh-config", "alpha")
	require.Equal(t, 0, res.code, res.all())
	home, _ := te.HomeDir()
	pub := filepath.Join(home, ".ssh", "id_ed25519.pub")
	require.Contains(t, res.stdout, "Host hubctl-alpha\n  HostName hubctl-"+p.ID+"\n  User jovyan\n  HostKeyAlias hubctl-"+p.ID+"\n")
	require.Contains(t, res.stdout, "  ProxyCommand '/opt/my tools/hubctl' --hub "+h.srv.URL+" --ca-file "+h.caFile+
		" pod ssh-proxy "+p.ID+" --key "+pub+"\n")
	require.NotContains(t, res.stdout, "IdentityFile", "ssh picks the default key")
	h.mu.Lock()
	require.Empty(t, h.execInput, "ssh-config pushes nothing")
	h.mu.Unlock()

	key := filepath.Join(t.TempDir(), "my key")
	require.NoError(t, os.WriteFile(key+".pub", []byte(testPubKey), 0o600))
	res = te.run("", "pod", "ssh-config", "alpha", "-i", key, "--user", "root")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "  User root\n")
	require.Contains(t, res.stdout, `  IdentityFile "`+key+`"`)
	require.Contains(t, res.stdout, "--key '"+key+".pub'")
}

func TestSSHQuoting(t *testing.T) {
	require.Equal(t, "/usr/bin/hubctl", shellQuote("/usr/bin/hubctl", false))
	require.Equal(t, `'it'\''s'`, shellQuote("it's", false))
	require.Equal(t, `"C:\Program Files\hubctl.exe"`, shellQuote(`C:\Program Files\hubctl.exe`, true))
	require.Equal(t, "''", shellQuote("", false))

	_, _, p, _ := sshEnv(t)
	a := &app{env: &Env{Executable: func() (string, error) { return "/x/100%/hubctl", nil }}}
	pc, err := a.proxyCommand(&Client{base: "https://hub"}, &settings{}, p, "")
	require.NoError(t, err)
	require.Equal(t, "'/x/100%%/hubctl' --hub https://hub pod ssh-proxy "+p.ID, pc, "ssh's %-tokens escaped")
}

func TestPodSSHProxyRefused(t *testing.T) {
	h, te, p, _ := sshEnv(t)
	// The fake hub answers the port-forward with 400 when port 2222 isn't
	// declared, as a hub without HUB_POD_TOOLS_IMAGE does.
	res := te.run("", "pod", "ssh-proxy", p.ID)
	require.Equal(t, 1, res.code, res.all())
	require.Empty(t, res.stdout, "stdout carries only the SSH stream")
	require.Contains(t, res.stderr, "SSH is not enabled on this hub")
	h.mu.Lock()
	require.Equal(t, "portforward ports=2222", h.actions[0])
	h.mu.Unlock()

	// --key pushes the key first.
	home, _ := te.HomeDir()
	res = te.run("", "pod", "ssh-proxy", p.ID, "--key", filepath.Join(home, ".ssh", "id_ed25519.pub"))
	require.Equal(t, 1, res.code, res.all())
	h.mu.Lock()
	require.Contains(t, string(h.execInput), "hubctl'")
	h.mu.Unlock()
}
