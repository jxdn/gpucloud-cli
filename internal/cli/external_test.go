package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-api/api"
)

// fakeExternal answers /api/v1/external-endpoints like the hub: admins
// create, delete and see everything; others the summary.
type fakeExternal struct {
	externals []api.ExternalEndpoint
	extKeys   map[string]string // ID -> API key received
}

func (h *fakeHub) registerExternal(mux *http.ServeMux) {
	view := func(tok *fakeToken, e api.ExternalEndpoint) any {
		if tok.user.Role == api.RoleAdmin {
			return e
		}
		return e.Summary()
	}
	mux.HandleFunc("GET /api/v1/external-endpoints", h.authed(func(w http.ResponseWriter, _ *http.Request, tok *fakeToken) {
		out := []any{}
		for _, e := range h.externals {
			out = append(out, view(tok, e))
		}
		writeJSONResp(w, http.StatusOK, out)
	}))
	mux.HandleFunc("GET /api/v1/external-endpoints/{id}", h.authed(func(w http.ResponseWriter, r *http.Request, tok *fakeToken) {
		for _, e := range h.externals {
			if e.ID == r.PathValue("id") {
				writeJSONResp(w, http.StatusOK, view(tok, e))
				return
			}
		}
		writeErr(w, http.StatusNotFound, api.CodeNotFound, "not found")
	}))
	mux.HandleFunc("POST /api/v1/external-endpoints", h.authed(func(w http.ResponseWriter, r *http.Request, tok *fakeToken) {
		if tok.user.Role != api.RoleAdmin {
			writeErr(w, http.StatusForbidden, api.CodeForbidden, "admins only")
			return
		}
		var req api.CreateExternalEndpointRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		e := api.ExternalEndpoint{ID: "ext-aaaaaaaaaa", Name: req.Name, UpstreamURL: req.UpstreamURL, Model: req.Model,
			HasAPIKey: req.APIKey != "", URL: "https://hub.example/ep/ext-aaaaaaaaaa/v1", Health: api.ExternalHealthUnknown}
		if h.extKeys == nil {
			h.extKeys = map[string]string{}
		}
		h.extKeys[e.ID] = req.APIKey
		h.externals = append(h.externals, e)
		writeJSONResp(w, http.StatusCreated, e)
	}))
	mux.HandleFunc("DELETE /api/v1/external-endpoints/{id}", h.authed(func(w http.ResponseWriter, r *http.Request, _ *fakeToken) {
		for i, e := range h.externals {
			if e.ID == r.PathValue("id") {
				h.externals = append(h.externals[:i], h.externals[i+1:]...)
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		writeErr(w, http.StatusNotFound, api.CodeNotFound, "not found")
	}))
}

func TestExternalEndpoints(t *testing.T) {
	h := newFakeHub(t)
	admin := h.addUser("admin", api.RoleAdmin)
	alice := h.addUser("alice", api.RoleUser)
	te := newTestEnv(t)
	te.login(t, h, admin)

	res := te.run("sk-upstream\n", "inference", "external", "add", "lab-vllm",
		"--url", "http://10.1.2.3:8000/v1", "--model", "llama", "--api-key-stdin")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "https://hub.example/ep/ext-aaaaaaaaaa/v1")
	require.NotContains(t, res.all(), "sk-upstream")
	require.Equal(t, "sk-upstream", h.extKeys["ext-aaaaaaaaaa"])

	res = te.run("", "inference", "external", "add", "bad", "--url", "http://localhost/v1", "--model", "m")
	require.NotEqual(t, 0, res.code)
	require.Contains(t, res.all(), "upstreamURL")

	res = te.run("", "inference", "ext", "list")
	require.Equal(t, 0, res.code, res.all())
	require.Regexp(t, `lab-vllm\s+ext-aaaaaaaaaa\s+unknown\s+llama\s+http://10.1.2.3:8000/v1`, res.stdout)

	res = te.run("", "inference", "external", "get", "lab-vllm")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "set (never shown)")

	te2 := newTestEnv(t)
	te2.login(t, h, alice)
	res = te2.run("", "inference", "external", "get", "ext-aaaaaaaaaa", "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	require.NotContains(t, res.stdout, "10.1.2.3")
	res = te2.run("", "inference", "external", "list")
	require.Equal(t, 0, res.code, res.all())
	require.False(t, strings.Contains(res.stdout, "UPSTREAM"))

	res = te.run("", "inference", "external", "delete", "lab-vllm")
	require.Equal(t, 0, res.code, res.all())
	require.Empty(t, h.externals)
}
