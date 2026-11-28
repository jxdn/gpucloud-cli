package cli

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSaveConfigIsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hubctl", "config.json")
	// An existing, world-readable file is replaced by a 0600 one.
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("{}"), 0o644))

	want := Config{Hub: "https://hub.example.com", Token: "hub_pat_test", TokenID: "t-1"}
	require.NoError(t, saveConfig(path, want))
	st, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), st.Mode().Perm())

	got, err := loadConfig(path)
	require.NoError(t, err)
	require.Equal(t, want, got)

	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	require.Len(t, entries, 1, "no temp files left behind")

	require.NoError(t, deleteConfig(path))
	require.NoError(t, deleteConfig(path))
	got, err = loadConfig(path)
	require.NoError(t, err)
	require.Equal(t, Config{}, got)
}

func TestLoadConfigRejectsGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(path, []byte("not json"), 0o600))
	_, err := loadConfig(path)
	require.ErrorContains(t, err, path)
}

func TestDefaultConfigPath(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	home, err := os.UserHomeDir()
	require.NoError(t, err)

	p, err := defaultConfigPath(getenv)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, ".config", "hubctl", "config.json"), p)

	env["XDG_CONFIG_HOME"] = "/xdg"
	p, _ = defaultConfigPath(getenv)
	require.Equal(t, filepath.Join("/xdg", "hubctl", "config.json"), p)

	env["HUBCTL_CONFIG"] = "/custom/hubctl.json"
	p, _ = defaultConfigPath(getenv)
	require.Equal(t, "/custom/hubctl.json", p)
}

func TestNormaliseHubURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://localhost:8443":   "https://localhost:8443",
		"https://10.0.0.5/":        "https://10.0.0.5",
		"https://hub.example.com/": "https://hub.example.com",
	} {
		got, err := normaliseHubURL(in)
		require.NoError(t, err, in)
		require.Equal(t, want, got)
	}
	for _, bad := range []string{"http://localhost:8080", "localhost:8443", "https://", "https://u:p@hub", "https://hub?x=1", "ftp://hub"} {
		_, err := normaliseHubURL(bad)
		require.Error(t, err, bad)
	}
	require.Equal(t, "https://hub.example.com:8443", hubOrigin("https://hub.example.com:8443/base"))
}

func TestNoProxy(t *testing.T) {
	tests := []struct {
		host, list string
		want       bool
	}{
		{"10.0.0.5", "", false},
		{"localhost", "", true},
		{"127.0.0.1", "", true},
		{"::1", "", true},
		{"hub.example.com", "*", true},
		{"hub.example.com", "example.com", true},
		{"hub.example.com", ".example.com", true},
		{"hub.example.com", "other.com, hub.example.com:443", true},
		{"badexample.com", "example.com", false},
		{"10.0.0.5", "10.0.0.0/8", true},
		{"192.168.1.1", "10.0.0.0/8", false},
	}
	for _, tc := range tests {
		require.Equal(t, tc.want, noProxy(tc.host, tc.list), "%s in %q", tc.host, tc.list)
	}
}

func TestProxyFuncAllProxy(t *testing.T) {
	if os.Getenv("HTTPS_PROXY") != "" || os.Getenv("https_proxy") != "" {
		t.Skip("HTTPS_PROXY is set in this environment and takes precedence")
	}
	env := map[string]string{"ALL_PROXY": "socks5://127.0.0.1:1080", "NO_PROXY": "internal.example"}
	pf, err := proxyFunc("", func(k string) string { return env[k] })
	require.NoError(t, err)

	req, _ := http.NewRequest(http.MethodGet, "https://10.0.0.5/api/v1/clusters", nil)
	u, err := pf(req)
	require.NoError(t, err)
	require.Equal(t, "socks5://127.0.0.1:1080", u.String())

	req, _ = http.NewRequest(http.MethodGet, "https://hub.internal.example/", nil)
	u, err = pf(req)
	require.NoError(t, err)
	require.Nil(t, u)

	// An explicit proxy wins, even for loopback.
	pf, err = proxyFunc("socks5h://127.0.0.1:9050", func(string) string { return "" })
	require.NoError(t, err)
	req, _ = http.NewRequest(http.MethodGet, "https://127.0.0.1:8443/", nil)
	u, err = pf(req)
	require.NoError(t, err)
	require.Equal(t, "socks5h://127.0.0.1:9050", u.String())
}
