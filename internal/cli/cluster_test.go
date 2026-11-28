package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-api/api"
)

func loggedInAdmin(t *testing.T) (*fakeHub, *testEnv) {
	t.Helper()
	h := newFakeHub(t)
	te := newTestEnv(t)
	te.login(t, h, h.addUser("admin", api.RoleAdmin))
	return h, te
}

func TestClusterAdd(t *testing.T) {
	h, te := loggedInAdmin(t)

	res := te.run("", "cluster", "add", "edge-1")
	require.Equal(t, 0, res.code, res.all())
	require.Len(t, h.clusters, 1)
	id := h.clusters[0].ID
	require.Contains(t, res.stdout, "Cluster edge-1 added (id "+id)
	require.Contains(t, res.stdout, "curl -fsSL '"+h.srv.URL+"/api/v1/clusters/"+id+"/install.yaml?token=")
	require.Contains(t, res.stdout, "shown only this once")
	require.NotContains(t, res.stdout, "private CA")

	res = te.run("", "cluster", "add", "edge-1")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "already exists")

	res = te.run("", "cluster", "add", "Bad_Name")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "name")
}

func TestClusterAddPrivateCA(t *testing.T) {
	h, te := loggedInAdmin(t)
	h.caRequired = true

	res := te.run("", "cluster", "add", "edge-2")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "--cacert gpucloud-ca.pem")
	require.Contains(t, res.stdout, "private CA")
	require.Contains(t, res.stdout, h.srv.URL+"/ca.pem")
	require.Contains(t, res.stdout, "shasum -a 256 gpucloud-ca.pem")
	require.Contains(t, res.stdout, "cp \""+h.caFile+"\" gpucloud-ca.pem")

	sum := sha256.Sum256(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: h.srv.Certificate().Raw}))
	require.Contains(t, res.stdout, hex.EncodeToString(sum[:]))

	res = te.run("", "cluster", "add", "edge-3", "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	var resp api.CreateClusterResponse
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &resp))
	require.True(t, resp.CARequired)
	require.Equal(t, "edge-3", resp.Cluster.Name)
	require.NotEmpty(t, resp.Token)
}

func TestClusterAddWait(t *testing.T) {
	h, te := loggedInAdmin(t)
	h.connectAfter = 3

	res := te.run("", "cluster", "add", "edge-1", "--wait", "--timeout", "5s")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stderr, "Cluster edge-1 is Connected")

	h.connectAfter = 0
	res = te.run("", "cluster", "add", "edge-2", "--wait", "--timeout", "50ms")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "did not connect within 50ms")
}

func TestClusterListGetDelete(t *testing.T) {
	h, te := loggedInAdmin(t)
	a := h.addCluster("edge-a")
	b := h.addCluster("edge-b")
	// A cluster whose name looks like another cluster's ID: the ID wins.
	trick := h.addCluster(a.ID)

	res := te.run("", "cluster", "list")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "NAME")
	require.Contains(t, res.stdout, "edge-a")
	require.Contains(t, res.stdout, b.ID)

	res = te.run("", "cluster", "list", "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	var cls []api.Cluster
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &cls))
	require.Len(t, cls, 3)

	res = te.run("", "cluster", "get", "edge-b")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, b.ID)
	require.Contains(t, res.stdout, "Pending")

	res = te.run("", "cluster", "get", a.ID, "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	var got api.Cluster
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &got))
	require.Equal(t, "edge-a", got.Name)

	res = te.run("", "cluster", "get", trick.ID, "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &got))
	require.Equal(t, trick.ID, got.ID)

	res = te.run("", "cluster", "get", "nope")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, `no cluster with name or ID "nope"`)

	res = te.run("", "cluster", "delete", "edge-a")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "app.kubernetes.io/name=hub-agent")
	for _, c := range h.clusters {
		require.NotEqual(t, a.ID, c.ID)
	}
	res = te.run("", "cluster", "delete", b.ID)
	require.Equal(t, 0, res.code, res.all())
	require.Len(t, h.clusters, 1)
}

func TestClusterCommandsNeedLogin(t *testing.T) {
	te := newTestEnv(t)
	for _, args := range [][]string{
		{"cluster", "list"}, {"cluster", "get", "x"}, {"cluster", "add", "x"}, {"cluster", "delete", "x"},
		{"kubeconfig", "x"}, {"token", "list"}, {"user", "list"}, {"whoami"},
	} {
		res := te.run("", args...)
		require.Equal(t, 1, res.code, strings.Join(args, " "))
		require.Contains(t, res.stderr, "not logged in: run hubctl login", strings.Join(args, " "))
	}
}
