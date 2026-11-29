package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-api/api"
)

// P1-0 (doc 10 §2): admins create and change users with the user role.
func TestUserRoleCreate(t *testing.T) {
	h, te := loggedInAdmin(t)
	res := te.run("", "user", "create", "enduser", "--role", "user")
	require.Equal(t, 0, res.code, res.all())
	h.mu.Lock()
	u := h.userByName("enduser")
	h.mu.Unlock()
	require.NotNil(t, u)
	require.Equal(t, api.RoleUser, u.Role)

	res = te.run("", "user", "update", "enduser", "--role", "viewer")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, api.RoleViewer, u.Role)
	res = te.run("", "user", "set-role", "enduser", "user")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, api.RoleUser, u.Role)

	res = te.run("", "user", "create", "--help")
	require.Contains(t, res.stdout, "admin, operator, user or viewer")
}

func loggedInUser(t *testing.T) (*fakeHub, *testEnv) {
	t.Helper()
	h := newFakeHub(t)
	te := newTestEnv(t)
	te.login(t, h, h.addUser("enduser", api.RoleUser))
	return h, te
}

// A user has no kubectl: hubctl kubeconfig and hubctl kubectl say so.
func TestUserRoleNoKubectl(t *testing.T) {
	h, te := loggedInUser(t)
	h.addCluster("edge-1")
	for _, args := range [][]string{{"kubeconfig", "edge-1"}, {"kubectl", "edge-1", "--", "get", "pods"}} {
		res := te.run("", args...)
		require.Equal(t, 1, res.code, res.all())
		require.Contains(t, res.stderr, "your role (user) has no kubectl access through the hub", args)
		require.Empty(t, res.stdout, args)
	}

	// Other roles' 403s are not taken for this.
	_, te = loggedInAdmin(t)
	res := te.run("", "kubeconfig", "edge-1")
	require.Equal(t, 1, res.code)
	require.NotContains(t, res.stderr, "no kubectl access")
}

// A user's endpoint list and detail show the summary: name, ID, phase,
// model and URL, no clusters.
func TestUserRoleInference(t *testing.T) {
	h, te := loggedInUser(t)
	cl := h.addCluster("edge-1")
	ep := h.addEndpoint(cl, "qwen", api.PhaseReady)

	res := te.run("", "inference", "list")
	require.Equal(t, 0, res.code, res.all())
	lines := strings.Split(strings.TrimSpace(res.stdout), "\n")
	require.Len(t, lines, 2)
	require.Equal(t, []string{"NAME", "ID", "PHASE", "MODEL", "URL"}, strings.Fields(lines[0]))
	require.Equal(t, []string{"qwen", ep.ID, "Ready", ep.Model, ep.URL}, strings.Fields(lines[1]))
	require.NotContains(t, res.stdout, "edge-1")

	res = te.run("", "inference", "list", "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	var list []map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &list))
	require.Len(t, list, 1)
	require.Len(t, list[0], 5, "only the summary's fields: %v", list[0])

	res = te.run("", "inference", "get", ep.ID)
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, ep.URL)
	require.NotContains(t, res.stdout, "Cluster:")
	require.NotContains(t, res.stdout, "Runtime:")
	res = te.run("", "inference", "get", ep.ID, "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	var one map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &one))
	require.Len(t, one, 5)

	res = te.run("", "inference", "url", ep.ID)
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, ep.URL, strings.TrimSpace(res.stdout))

	// Clusters are hidden: --cluster and <cluster>/<name> point to the ID.
	res = te.run("", "inference", "list", "--cluster", "edge-1")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "without --cluster")
	res = te.run("", "inference", "url", "edge-1/qwen")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "address the endpoint by ID")
}
