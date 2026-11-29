package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-api/api"
)

// ---------- fake hub: runtimes and inference (spec 09 §7.1) ----------

// fakeInference is the inference part of fakeHub; its fields are guarded by fakeHub.mu.
type fakeInference struct {
	runtimes  []api.Runtime
	endpoints []api.InferenceEndpoint
	// creates counts POST /inference calls; lastBody is the last one's raw JSON.
	creates  int
	lastBody map[string]any
	// rejectCreate, when set, is the error answer to POST /inference after the
	// fake's own validation (like the hub's render check).
	rejectCreate *api.APIError
	rejectStatus int
	// phases are the phases GET /inference/{id} reports, one per poll; the
	// last one sticks. failGets answers that many GETs with 503 first.
	phases     []api.EndpointPhase
	failMsg    string
	failGets   int
	listQuery  []string // raw query of every GET /inference
	deleteSeen []string
}

func (h *fakeHub) registerInference(mux *http.ServeMux) {
	h.runtimes = []api.Runtime{
		{ID: api.RuntimeVLLM, DisplayName: "vLLM (GPU)", ModelHint: "Qwen/Qwen2.5-1.5B-Instruct", DefaultGPUs: 1, RequiresGPU: true, DefaultCPU: "4", DefaultMemory: "16Gi"},
		{ID: api.RuntimeLlamaCPP, DisplayName: "llama.cpp (CPU)", ModelHint: llamaModel, DefaultCPU: "1", DefaultMemory: "2Gi"},
	}
	mux.HandleFunc("GET /api/v1/runtimes", h.authed(h.listRuntimes))
	mux.HandleFunc("GET /api/v1/inference", h.authed(h.listInference))
	mux.HandleFunc("POST /api/v1/inference", h.authed(h.createInference))
	mux.HandleFunc("GET /api/v1/inference/{id}", h.authed(h.getInference))
	mux.HandleFunc("DELETE /api/v1/inference/{id}", h.authed(h.deleteInference))
}

const llamaModel = "Qwen/Qwen2.5-0.5B-Instruct-GGUF:qwen2.5-0.5b-instruct-q4_k_m.gguf"

func (h *fakeHub) listRuntimes(w http.ResponseWriter, _ *http.Request, _ *fakeToken) {
	writeJSONResp(w, http.StatusOK, h.runtimes)
}

func (h *fakeHub) listInference(w http.ResponseWriter, r *http.Request, caller *fakeToken) {
	h.listQuery = append(h.listQuery, r.URL.RawQuery)
	if caller.user.Role == api.RoleUser { // the summary, unfiltered (doc 10 §2)
		out := []api.InferenceEndpointSummary{}
		for _, ep := range h.endpoints {
			out = append(out, ep.Summary())
		}
		writeJSONResp(w, http.StatusOK, out)
		return
	}
	cid := r.URL.Query().Get("clusterId")
	out := []api.InferenceEndpoint{}
	for _, ep := range h.endpoints {
		if cid == "" || ep.ClusterID == cid {
			out = append(out, ep)
		}
	}
	writeJSONResp(w, http.StatusOK, out)
}

func (h *fakeHub) createInference(w http.ResponseWriter, r *http.Request, caller *fakeToken) {
	if caller.user.Role == api.RoleViewer || caller.user.Role == api.RoleUser {
		writeErr(w, http.StatusForbidden, api.CodeForbidden, "this needs the operator role")
		return
	}
	h.creates++
	b, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, api.CodeValidation, "read body")
		return
	}
	h.lastBody = nil // Unmarshal would merge into the previous map
	var req api.CreateInferenceRequest
	if json.Unmarshal(b, &h.lastBody) != nil || json.Unmarshal(b, &req) != nil {
		writeErr(w, http.StatusBadRequest, api.CodeValidation, "invalid JSON")
		return
	}
	if err := req.Validate(h.runtimes); err != nil {
		writeErr(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}
	if h.rejectCreate != nil {
		writeJSONResp(w, h.rejectStatus, h.rejectCreate)
		return
	}
	var cl *api.Cluster
	for i := range h.clusters {
		if h.clusters[i].ID == req.ClusterID {
			cl = &h.clusters[i]
		}
	}
	if cl == nil {
		writeErr(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("cluster %q not found", req.ClusterID))
		return
	}
	for _, ep := range h.endpoints {
		if ep.ClusterID == cl.ID && ep.Name == req.Name && ep.Phase != api.PhaseDeleting {
			writeErr(w, http.StatusConflict, api.CodeConflict, fmt.Sprintf("an endpoint named %q already exists in this cluster", req.Name))
			return
		}
	}
	rt, _ := findFakeRuntime(h.runtimes, req.Runtime)
	ep := h.newEndpointLocked(*cl, req.Name, req.Runtime, req.Model)
	ep.GPUs, ep.Replicas = req.EffectiveGPUs(rt), req.EffectiveReplicas()
	ep.CPU, ep.Memory, ep.ExtraArgs, ep.Env = req.CPU, req.Memory, req.ExtraArgs, req.Env
	h.endpoints[len(h.endpoints)-1] = ep
	writeJSONResp(w, http.StatusCreated, ep)
}

func findFakeRuntime(rts []api.Runtime, id string) (api.Runtime, bool) {
	for _, rt := range rts {
		if rt.ID == id {
			return rt, true
		}
	}
	return api.Runtime{}, false
}

func (h *fakeHub) newEndpointLocked(cl api.Cluster, name, runtime, model string) api.InferenceEndpoint {
	now := time.Now().UTC()
	id := h.id("ep-")
	ep := api.InferenceEndpoint{
		ID: id, ClusterID: cl.ID, ClusterName: cl.Name, Name: name, Runtime: runtime, Model: model,
		Replicas: 1, Phase: api.PhasePending, Message: "waiting for agent",
		URL: h.srv.URL + "/ep/" + id + "/v1", CreatedAt: now, UpdatedAt: now,
	}
	h.endpoints = append(h.endpoints, ep)
	return ep
}

// addEndpoint stores an endpoint in the given phase and returns it.
func (h *fakeHub) addEndpoint(cl api.Cluster, name string, phase api.EndpointPhase) api.InferenceEndpoint {
	h.mu.Lock()
	defer h.mu.Unlock()
	ep := h.newEndpointLocked(cl, name, api.RuntimeLlamaCPP, llamaModel)
	ep.Phase = phase
	h.endpoints[len(h.endpoints)-1] = ep
	return ep
}

func (h *fakeHub) endpointIndex(id string) int {
	for i, ep := range h.endpoints {
		if ep.ID == id {
			return i
		}
	}
	return -1
}

func (h *fakeHub) getInference(w http.ResponseWriter, r *http.Request, caller *fakeToken) {
	if h.failGets > 0 {
		h.failGets--
		writeErr(w, http.StatusServiceUnavailable, "", "hub restarting")
		return
	}
	i := h.endpointIndex(r.PathValue("id"))
	if i < 0 {
		writeErr(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("inference endpoint %q not found", r.PathValue("id")))
		return
	}
	if len(h.phases) > 0 {
		ep := &h.endpoints[i]
		ep.Phase, ep.Message = h.phases[0], ""
		switch ep.Phase {
		case api.PhaseReady:
			ep.ReadyReplicas = ep.Replicas
		case api.PhaseFailed:
			ep.Message = h.failMsg
		case api.PhaseDeploying:
			ep.Message = "0/1 replicas ready"
		}
		if len(h.phases) > 1 {
			h.phases = h.phases[1:]
		}
	}
	if caller.user.Role == api.RoleUser {
		writeJSONResp(w, http.StatusOK, h.endpoints[i].Summary())
		return
	}
	writeJSONResp(w, http.StatusOK, h.endpoints[i])
}

func (h *fakeHub) deleteInference(w http.ResponseWriter, r *http.Request, caller *fakeToken) {
	if caller.user.Role == api.RoleViewer || caller.user.Role == api.RoleUser {
		writeErr(w, http.StatusForbidden, api.CodeForbidden, "this needs the operator role")
		return
	}
	i := h.endpointIndex(r.PathValue("id"))
	if i < 0 {
		writeErr(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("inference endpoint %q not found", r.PathValue("id")))
		return
	}
	h.deleteSeen = append(h.deleteSeen, r.PathValue("id"))
	h.endpoints[i].Phase = api.PhaseDeleting
	writeJSONResp(w, http.StatusAccepted, h.endpoints[i])
}

func (h *fakeHub) creates0() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.creates
}

// ---------- tests ----------

func TestRuntimeList(t *testing.T) {
	_, te := loggedInAdmin(t)

	res := te.run("", "runtime", "list")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "REQUIRES GPU")
	require.Contains(t, res.stdout, "llama.cpp (CPU)")
	require.Contains(t, res.stdout, llamaModel)

	res = te.run("", "runtime", "list", "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	var rts []api.Runtime
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &rts))
	require.Len(t, rts, 2)
	require.Equal(t, api.RuntimeVLLM, rts[0].ID)
}

func TestInferenceDeployFlagsToBody(t *testing.T) {
	h, te := loggedInAdmin(t)
	cl := h.addCluster("edge-1")

	res := te.run("", "inference", "deploy", "qwen-small", "--cluster", "edge-1", "--runtime", "llamacpp",
		"--model", llamaModel, "--gpus", "0", "--replicas", "2", "--cpu", "500m", "--memory", "1Gi",
		"--arg=--threads=2", "--arg", "--ctx-size", "--arg", "a,b",
		"--env", "A=1", "--env", "B=x=y", "--env", "EMPTY=")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, 1, h.creates0())
	require.Equal(t, map[string]any{
		"clusterId": cl.ID, "name": "qwen-small", "runtime": "llamacpp", "model": llamaModel,
		"gpus": float64(0), "replicas": float64(2), "cpu": "500m", "memory": "1Gi",
		"extraArgs": []any{"--threads=2", "--ctx-size", "a,b"},
		"env":       map[string]any{"A": "1", "B": "x=y", "EMPTY": ""},
	}, h.lastBody)

	ep := h.endpoints[0]
	require.Contains(t, res.stdout, "Inference endpoint qwen-small created on cluster edge-1 (id "+ep.ID+", phase Pending)")
	require.Contains(t, res.stdout, "URL: "+h.srv.URL+"/ep/"+ep.ID+"/v1")
	require.Contains(t, res.stdout, "hubctl inference get edge-1/qwen-small")

	// Without --gpus and --replicas the body leaves them out (runtime defaults);
	// the cluster may be given by ID; -o json prints the created endpoint.
	res = te.run("", "inference", "deploy", "qwen-two", "--cluster", cl.ID, "--runtime", "llamacpp", "--model", llamaModel, "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, map[string]any{"clusterId": cl.ID, "name": "qwen-two", "runtime": "llamacpp", "model": llamaModel}, h.lastBody)
	var got api.InferenceEndpoint
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &got))
	require.Equal(t, "qwen-two", got.Name)
	require.Equal(t, 1, got.Replicas)
	require.Equal(t, api.PhasePending, got.Phase)
}

func TestInferenceDeployEnvErrors(t *testing.T) {
	h, te := loggedInAdmin(t)
	h.addCluster("edge-1")
	base := []string{"inference", "deploy", "qwen", "--cluster", "edge-1", "--runtime", "llamacpp", "--model", llamaModel}

	for _, tc := range []struct {
		env, want string
	}{
		{"NOVALUE", `--env "NOVALUE": want KEY=VALUE`},
		{"=s3cret-value", "--env with an empty name: want KEY=VALUE"},
		{"1BAD=x", `env: invalid variable name "1BAD"`},
	} {
		res := te.run("", append(base, "--env", tc.env)...)
		require.Equal(t, 1, res.code, tc.env)
		require.Contains(t, res.stderr, tc.want, tc.env)
		require.NotContains(t, res.stderr, "s3cret")
	}
	res := te.run("", append(base, "--env", "A=s3cret", "--env", "A=other")...)
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "--env A is given more than once")
	require.NotContains(t, res.stderr, "s3cret")

	require.Equal(t, 0, h.creates0(), "bad --env must not reach the hub")
}

func TestParseEnvFlags(t *testing.T) {
	env, err := parseEnvFlags(nil)
	require.NoError(t, err)
	require.Nil(t, env)

	env, err = parseEnvFlags([]string{"HF_HOME=/models", "OPTS=--a=b --c", "E="})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"HF_HOME": "/models", "OPTS": "--a=b --c", "E": ""}, env)
}

func TestInferenceDeployValidation(t *testing.T) {
	h, te := loggedInAdmin(t)
	h.addCluster("edge-1")

	// Client-side: every field error at once, nothing sent.
	res := te.run("", "inference", "deploy", "Bad_Name", "--cluster", "edge-1", "--runtime", "mock", "--model", "has space", "--replicas", "9")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "invalid inference endpoint: name: must be")
	require.Contains(t, res.stderr, `runtime: unknown runtime "mock" (available: vllm, llamacpp)`)
	require.Contains(t, res.stderr, "model: must not contain whitespace")
	require.Contains(t, res.stderr, "replicas: must be between 1 and 4")
	require.Equal(t, 0, h.creates0())

	res = te.run("", "inference", "deploy", "qwen", "--runtime", "llamacpp", "--model", llamaModel)
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, `required flag(s) "cluster" not set`)

	res = te.run("", "inference", "deploy", "qwen", "--cluster", "nope", "--runtime", "llamacpp", "--model", llamaModel)
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, `no cluster with name or ID "nope"`)

	// The hub is the authority: its 400 validation message is shown.
	h.mu.Lock()
	h.rejectStatus = http.StatusBadRequest
	h.rejectCreate = &api.APIError{Code: api.CodeValidation, Error: "extraArgs[0]: --port is set by the hub"}
	h.mu.Unlock()
	res = te.run("", "inference", "deploy", "qwen", "--cluster", "edge-1", "--runtime", "llamacpp", "--model", llamaModel, "--arg=--port=1")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "extraArgs[0]: --port is set by the hub (HTTP 400, validation)")

	// The cluster went away between resolving and creating: the hub's 404.
	h.mu.Lock()
	h.rejectStatus = http.StatusNotFound
	h.rejectCreate = &api.APIError{Code: api.CodeNotFound, Error: `cluster "c-x" not found`}
	h.mu.Unlock()
	res = te.run("", "inference", "deploy", "qwen", "--cluster", "edge-1", "--runtime", "llamacpp", "--model", llamaModel)
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, `cluster "c-x" not found (HTTP 404, not_found)`)
}

func TestInferenceDeployConflictAndForbidden(t *testing.T) {
	h, te := loggedInAdmin(t)
	cl := h.addCluster("edge-1")
	h.addEndpoint(cl, "qwen", api.PhaseReady)

	res := te.run("", "inference", "deploy", "qwen", "--cluster", "edge-1", "--runtime", "llamacpp", "--model", llamaModel)
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, `an endpoint named "qwen" already exists in this cluster (HTTP 409, conflict)`)

	viewer := newTestEnv(t)
	viewer.login(t, h, h.addUser("vic", api.RoleViewer))
	res = viewer.run("", "inference", "deploy", "other", "--cluster", "edge-1", "--runtime", "llamacpp", "--model", llamaModel)
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "this needs the operator role (HTTP 403, forbidden)")
}

func TestInferenceDeployWait(t *testing.T) {
	h, te := loggedInAdmin(t)
	h.addCluster("edge-1")
	deploy := func(name string, extra ...string) result {
		args := append([]string{"inference", "deploy", name, "--cluster", "edge-1", "--runtime", "llamacpp", "--model", llamaModel, "--wait"}, extra...)
		return te.run("", args...)
	}
	setPhases := func(failGets int, ps ...api.EndpointPhase) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.phases, h.failGets = ps, failGets
	}

	setPhases(0, api.PhasePending, api.PhaseDeploying, api.PhaseDeploying, api.PhaseReady)
	res := deploy("ready-1", "--timeout", "5s")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stderr, "Waiting up to 5s for ready-1 to be Ready")
	require.Contains(t, res.stderr, "Deploying, 0/1 replicas ready: 0/1 replicas ready")
	require.Equal(t, 1, strings.Count(res.stderr, "Deploying,"), "unchanged phases are printed once")
	ep := h.endpoints[0]
	require.Contains(t, res.stdout, "Inference endpoint ready-1 is Ready: "+ep.URL)

	// -o json --wait prints only the final endpoint.
	setPhases(0, api.PhaseDeploying, api.PhaseReady)
	res = deploy("ready-2", "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	var got api.InferenceEndpoint
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &got))
	require.Equal(t, api.PhaseReady, got.Phase)
	require.Equal(t, 1, got.ReadyReplicas)

	// 5xx answers while waiting are retried.
	setPhases(2, api.PhaseReady)
	res = deploy("ready-3", "--timeout", "5s")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stderr, "retrying")
	require.Contains(t, res.stdout, "is Ready")

	h.mu.Lock()
	h.failMsg = "ImagePullBackOff: image not found"
	h.mu.Unlock()
	setPhases(0, api.PhaseDeploying, api.PhaseFailed)
	res = deploy("broken", "--timeout", "5s")
	require.Equal(t, 1, res.code, res.all())
	require.Contains(t, res.stderr, "inference endpoint broken failed: ImagePullBackOff: image not found")
	require.NotContains(t, res.stdout, "is Ready")

	setPhases(0, api.PhasePending)
	res = deploy("slow", "--timeout", "50ms")
	require.Equal(t, 1, res.code, res.all())
	require.Contains(t, res.stderr, "inference endpoint slow is not Ready after 50ms (phase Pending)")
	require.Contains(t, res.stderr, "hubctl inference get edge-1/slow")
}

func TestInferenceList(t *testing.T) {
	h, te := loggedInAdmin(t)
	a := h.addCluster("edge-a")
	b := h.addCluster("edge-b")
	ea := h.addEndpoint(a, "qwen", api.PhaseReady)
	eb := h.addEndpoint(b, "llama", api.PhaseDeploying)

	res := te.run("", "inference", "list")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "CLUSTER")
	require.Contains(t, res.stdout, ea.ID)
	require.Contains(t, res.stdout, eb.ID)
	require.Contains(t, res.stdout, "Deploying")

	res = te.run("", "inference", "list", "--cluster", "edge-b", "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	var eps []api.InferenceEndpoint
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &eps))
	require.Len(t, eps, 1)
	require.Equal(t, eb.ID, eps[0].ID)
	require.Equal(t, "clusterId="+b.ID, h.listQuery[len(h.listQuery)-1])

	res = te.run("", "inference", "list", "--cluster", "nope")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, `no cluster with name or ID "nope"`)
}

func TestInferenceGet(t *testing.T) {
	h, te := loggedInAdmin(t)
	cl := h.addCluster("edge-1")
	old := h.addEndpoint(cl, "qwen", api.PhaseDeleting)
	live := h.addEndpoint(cl, "qwen", api.PhaseReady)
	h.mu.Lock()
	h.endpoints[1].Env = map[string]string{"HF_TOKEN": "s3cret-hf", "B": "x"}
	h.mu.Unlock()

	// By cluster name / name: the live endpoint wins over one being deleted.
	res := te.run("", "inference", "get", "edge-1/qwen")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, live.ID)
	require.Contains(t, res.stdout, "edge-1 ("+cl.ID+")")
	require.Contains(t, res.stdout, "Ready")
	require.Contains(t, res.stdout, "B, HF_TOKEN (values: -o json)")
	require.NotContains(t, res.stdout, "s3cret-hf", "env values stay out of the table")

	// By cluster ID / name, and by endpoint ID.
	res = te.run("", "inference", "get", cl.ID+"/qwen", "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	var got api.InferenceEndpoint
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &got))
	require.Equal(t, live.ID, got.ID)

	res = te.run("", "inference", "get", old.ID, "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &got))
	require.Equal(t, api.PhaseDeleting, got.Phase)

	for _, tc := range []struct{ arg, want string }{
		{"edge-1/nope", `no inference endpoint named "nope" on cluster edge-1`},
		{"nope/qwen", `no cluster with name or ID "nope"`},
		{"ep-0000000099", `no inference endpoint with ID "ep-0000000099": address endpoints by ID or as <cluster>/<name>`},
		{"edge-1/", `invalid endpoint "edge-1/": want an ID or <cluster>/<name>`},
		{"a/b/c", `invalid endpoint "a/b/c"`},
	} {
		res = te.run("", "inference", "get", tc.arg)
		require.Equal(t, 1, res.code, tc.arg)
		require.Contains(t, res.stderr, tc.want, tc.arg)
	}
}

func TestInferenceDelete(t *testing.T) {
	h, te := loggedInAdmin(t)
	cl := h.addCluster("edge-1")
	a := h.addEndpoint(cl, "qwen", api.PhaseReady)
	b := h.addEndpoint(cl, "llama", api.PhaseReady)

	res := te.run("", "inference", "delete", "edge-1/qwen")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "Inference endpoint qwen ("+a.ID+") on cluster edge-1 is being deleted (phase Deleting)")
	require.Equal(t, []string{a.ID}, h.deleteSeen)

	res = te.run("", "inference", "delete", b.ID, "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	var got api.InferenceEndpoint
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &got))
	require.Equal(t, api.PhaseDeleting, got.Phase)
	require.Equal(t, b.ID, got.ID)

	res = te.run("", "inference", "delete", "edge-1/nope")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, `no inference endpoint named "nope"`)
	require.Len(t, h.deleteSeen, 2)
}

func TestInferenceURL(t *testing.T) {
	h, te := loggedInAdmin(t)
	cl := h.addCluster("edge-1")
	ready := h.addEndpoint(cl, "qwen", api.PhaseReady)
	pending := h.addEndpoint(cl, "llama", api.PhaseDeploying)

	res := te.run("", "inference", "url", "edge-1/qwen")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, h.srv.URL+"/ep/"+ready.ID+"/v1\n", res.stdout)
	require.Empty(t, res.stderr)

	res = te.run("", "inference", "url", pending.ID, "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	var got endpointURL
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &got))
	require.Equal(t, endpointURL{ID: pending.ID, URL: pending.URL, Phase: api.PhaseDeploying}, got)
	require.Contains(t, res.stderr, "llama is Deploying; calls fail with 503 until it is Ready")

	res = te.run("", "inference", "url", "ep-0000000099")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, `no inference endpoint with ID "ep-0000000099"`)
}

func TestInferenceAuthErrors(t *testing.T) {
	h, te := loggedInAdmin(t)
	h.addCluster("edge-1")

	// A revoked token: the hub's 401 comes with the hint to log in again,
	// and the token itself is never printed.
	secret := te.config(t).Token
	h.mu.Lock()
	h.tokens = nil
	h.mu.Unlock()
	for _, args := range [][]string{
		{"runtime", "list"}, {"inference", "list"}, {"inference", "get", "ep-0000000001"},
		{"inference", "deploy", "q", "--cluster", "edge-1", "--runtime", "llamacpp", "--model", llamaModel},
	} {
		res := te.run("", args...)
		require.Equal(t, 1, res.code, strings.Join(args, " "))
		require.Contains(t, res.stderr, "your token is missing, expired or revoked: run hubctl login", strings.Join(args, " "))
		require.NotContains(t, res.all(), secret)
	}

	fresh := newTestEnv(t)
	for _, args := range [][]string{
		{"runtime", "list"}, {"inference", "list"}, {"inference", "get", "x"}, {"inference", "delete", "x"},
		{"inference", "url", "x"}, {"inference", "deploy", "q", "--cluster", "c", "--runtime", "r", "--model", "m"},
	} {
		res := fresh.run("", args...)
		require.Equal(t, 1, res.code, strings.Join(args, " "))
		require.Contains(t, res.stderr, "not logged in: run hubctl login", strings.Join(args, " "))
	}
}
