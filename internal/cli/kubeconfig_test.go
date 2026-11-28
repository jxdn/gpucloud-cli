package cli

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-api/api"
)

// socksServer is a minimal SOCKS5 proxy (no auth, CONNECT only) that records
// the targets it connected to, like `ssh -D`.
type socksServer struct {
	ln      net.Listener
	mu      sync.Mutex
	targets []string
}

func newSocksServer(t *testing.T) *socksServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &socksServer{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.handle(c)
		}
	}()
	return s
}

func (s *socksServer) url() string { return "socks5://" + s.ln.Addr().String() }

func (s *socksServer) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.targets...)
}

func (s *socksServer) handle(c net.Conn) {
	defer func() { _ = c.Close() }()
	buf := make([]byte, 256)
	// Greeting: VER NMETHODS METHODS...; answer "no authentication".
	if _, err := io.ReadFull(c, buf[:2]); err != nil || buf[0] != 5 {
		return
	}
	if _, err := io.ReadFull(c, buf[:buf[1]]); err != nil {
		return
	}
	if _, err := c.Write([]byte{5, 0}); err != nil {
		return
	}
	// Request: VER CMD RSV ATYP ADDR PORT.
	if _, err := io.ReadFull(c, buf[:4]); err != nil || buf[1] != 1 {
		return
	}
	var host string
	switch buf[3] {
	case 1, 4:
		n := 4
		if buf[3] == 4 {
			n = 16
		}
		if _, err := io.ReadFull(c, buf[:n]); err != nil {
			return
		}
		host = net.IP(buf[:n]).String()
	case 3:
		if _, err := io.ReadFull(c, buf[:1]); err != nil {
			return
		}
		n := int(buf[0])
		if _, err := io.ReadFull(c, buf[:n]); err != nil {
			return
		}
		host = string(buf[:n])
	default:
		return
	}
	if _, err := io.ReadFull(c, buf[:2]); err != nil {
		return
	}
	target := net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(buf[:2]))))
	s.mu.Lock()
	s.targets = append(s.targets, target)
	s.mu.Unlock()

	up, err := net.Dial("tcp", target)
	if err != nil {
		_, _ = c.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer func() { _ = up.Close() }()
	if _, err := c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	go func() { _, _ = io.Copy(up, c) }()
	_, _ = io.Copy(c, up)
}

func parseKubeconfig(t *testing.T, s string) kubeconfig {
	t.Helper()
	var kc kubeconfig
	require.NoError(t, json.Unmarshal([]byte(s), &kc), s)
	return kc
}

func TestKubeconfigThroughSOCKSProxy(t *testing.T) {
	h := newFakeHub(t)
	admin := h.addUser("admin", api.RoleAdmin)
	cl := h.addCluster("edge-1")
	socks := newSocksServer(t)
	te := newTestEnv(t)

	// Login goes through the proxy and saves it.
	te.login(t, h, admin, "--proxy-url", socks.url())
	hubAddr := strings.TrimPrefix(h.srv.URL, "https://")
	require.Contains(t, socks.seen(), hubAddr)
	cfg := te.config(t)
	require.Equal(t, socks.url(), cfg.ProxyURL)

	res := te.run("", "kubeconfig", "edge-1")
	require.Equal(t, 0, res.code, res.all())
	kc := parseKubeconfig(t, res.stdout)
	require.Equal(t, "v1", kc.APIVersion)
	require.Equal(t, "Config", kc.Kind)
	require.Len(t, kc.Clusters, 1)
	require.Equal(t, "edge-1", kc.Clusters[0].Name)
	require.Equal(t, h.srv.URL+"/k8s/"+cl.ID, kc.Clusters[0].Cluster.Server)
	caPEM, err := os.ReadFile(h.caFile)
	require.NoError(t, err)
	require.Equal(t, caPEM, kc.Clusters[0].Cluster.CertificateAuthorityData)
	require.Equal(t, socks.url(), kc.Clusters[0].Cluster.ProxyURL)
	require.Equal(t, []namedKubeUser{{Name: "hub", User: kubeUser{Token: cfg.Token}}}, kc.Users)
	require.Equal(t, []namedKubeContext{{Name: "edge-1", Context: kubeContext{Cluster: "edge-1", User: "hub", Namespace: "hub-workloads"}}}, kc.Contexts)
	require.Equal(t, "edge-1", kc.CurrentContext)
	// The raw output uses kubectl's field names, CA as base64.
	require.Contains(t, res.stdout, `"certificate-authority-data": "`)
	require.Contains(t, res.stdout, `"proxy-url": "`+socks.url()+`"`)
	require.Contains(t, res.stdout, `"current-context": "edge-1"`)

	// --cluster with an ID, and --token embeds a different token.
	other := h.addToken(admin, "for-kubeconfig")
	res = te.run("", "kubeconfig", "--cluster", cl.ID, "--token", other.secret)
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, other.secret, parseKubeconfig(t, res.stdout).Users[0].User.Token)

	res = te.run("", "kubeconfig", "edge-1", "--cluster", "edge-1")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "not both")
	res = te.run("", "kubeconfig")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "which cluster")
}

func TestBuildKubeconfigPublicCANoProxy(t *testing.T) {
	b, err := buildKubeconfig(kubeconfigParams{Hub: "https://hub.example.com", ClusterID: "c-abc", ClusterName: "edge", Token: "hub_pat_x"})
	require.NoError(t, err)
	require.NotContains(t, string(b), "certificate-authority-data")
	require.NotContains(t, string(b), "proxy-url")
	require.Equal(t, "https://hub.example.com/k8s/c-abc", parseKubeconfig(t, string(b)).Clusters[0].Cluster.Server)

	_, err = buildKubeconfig(kubeconfigParams{Hub: "https://hub.example.com", ClusterID: "c-abc", ClusterName: "edge"})
	require.ErrorIs(t, err, errNotLoggedIn)
}

func TestInvalidProxyURL(t *testing.T) {
	h := newFakeHub(t)
	u := h.addUser("admin", api.RoleAdmin)
	te := newTestEnv(t)
	res := te.run(u.password+"\n", "login", "--hub", h.srv.URL, "--ca-file", h.caFile, "--username", "admin",
		"--password-stdin", "--proxy-url", "ftp://127.0.0.1:21")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "socks5")
}

func TestKubectlRunsWithTempKubeconfig(t *testing.T) {
	h, te := loggedInAdmin(t)
	cl := h.addCluster("edge-1")

	var gotArgs []string
	var gotKC kubeconfig
	te.kubectl = func(args []string, _ io.Reader, stdout, _ io.Writer) (int, error) {
		gotArgs = args
		b, err := os.ReadFile(args[1])
		require.NoError(t, err)
		gotKC = parseKubeconfig(t, string(b))
		st, err := os.Stat(args[1])
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), st.Mode().Perm())
		_, _ = io.WriteString(stdout, "pod-1 Running\n")
		return 0, nil
	}
	res := te.run("", "kubectl", "edge-1", "--", "get", "pods", "-n", "hub-workloads", "--cluster", "ignored")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, "pod-1 Running\n", res.stdout)
	require.Len(t, gotArgs, 8)
	require.Equal(t, "--kubeconfig", gotArgs[0])
	require.Equal(t, []string{"get", "pods", "-n", "hub-workloads", "--cluster", "ignored"}, gotArgs[2:])
	require.Equal(t, h.srv.URL+"/k8s/"+cl.ID, gotKC.Clusters[0].Cluster.Server)
	require.NoFileExists(t, gotArgs[1], "the temp kubeconfig is deleted")

	// kubectl's exit code becomes hubctl's, without an extra error line.
	te.kubectl = func([]string, io.Reader, io.Writer, io.Writer) (int, error) { return 3, nil }
	res = te.run("", "kubectl", "--cluster", cl.ID, "--", "get", "nodes")
	require.Equal(t, 3, res.code)
	require.Empty(t, res.stderr)
}

func TestSplitKubectlArgs(t *testing.T) {
	tests := []struct {
		name        string
		flag        string
		args        []string
		dash        int
		wantCluster string
		wantArgs    []string
		wantErr     string
	}{
		{name: "positional", args: []string{"edge-1", "get", "pods"}, dash: 1, wantCluster: "edge-1", wantArgs: []string{"get", "pods"}},
		{name: "flag", flag: "edge-1", args: []string{"get", "pods"}, dash: 0, wantCluster: "edge-1", wantArgs: []string{"get", "pods"}},
		{name: "kubectl flags kept", args: []string{"c-1", "exec", "-it", "p", "--", "sh"}, dash: 1, wantCluster: "c-1", wantArgs: []string{"exec", "-it", "p", "--", "sh"}},
		{name: "no dash", args: []string{"edge-1", "get", "pods"}, dash: -1, wantErr: "after --"},
		{name: "no cluster", args: []string{"get"}, dash: 0, wantErr: "which cluster"},
		{name: "no kubectl args", args: []string{"edge-1"}, dash: -1, wantErr: "no kubectl arguments"},
		{name: "flag and positional", flag: "edge-1", args: []string{"edge-2", "get"}, dash: 1, wantErr: "after --"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cluster, args, err := splitKubectlArgs(tc.flag, tc.args, tc.dash)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantCluster, cluster)
			require.Equal(t, tc.wantArgs, args)
		})
	}
}

func TestKubectlArgs(t *testing.T) {
	require.Equal(t, []string{"--kubeconfig", "/tmp/kc.json", "get", "pods", "-A"},
		kubectlArgs("/tmp/kc.json", []string{"get", "pods", "-A"}))
	require.Equal(t, []string{"--kubeconfig", "/tmp/kc.json"}, kubectlArgs("/tmp/kc.json", nil))
}
