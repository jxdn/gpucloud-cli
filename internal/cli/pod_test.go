package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
)

// ---------- fake hub: GPU pods (spec 13 §5) ----------

// fakePods is the pods part of fakeHub; its fields are guarded by fakeHub.mu.
type fakePods struct {
	offers       []api.GPUOffer
	templates    []api.PodTemplate
	pods         []api.Pod
	offerQuery   []string              // raw query of every GET /pods/offers
	podListQuery []string              // raw query of every GET /pods
	created      *api.CreatePodRequest // the last POST /pods body
	actions      []string              // "stop <id>", "delete <id>", ...
	logsQuery    string
	// podPhases are the phases GET /pods/{id} reports, one per poll; the last sticks.
	podPhases []api.PodPhase
	// execResizes records resize frames; execErrorClose makes exec end with an error close.
	execResizes    []execControl
	execErrorClose string
	execExitReason string // the normal close's reason after stdin_eof
	execQuery      string // the last exec request's query
	execSawCtrlD   bool   // a stdin frame carried 0x04
	execInput      []byte // every stdin frame, in order
	execLimited    string // an error code for a 429 answer to exec
	// execShell, when set, runs the exec: stdin is the piped input, out
	// gets stdout and stderr merged, and its result is the exit code.
	execShell func(ctx context.Context, stdin io.Reader, out io.Writer) int
}

func (h *fakeHub) registerPods(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/pods/offers", h.authed(h.listOffers))
	mux.HandleFunc("GET /api/v1/pods/templates", h.authed(func(w http.ResponseWriter, _ *http.Request, _ *fakeToken) {
		writeJSONResp(w, http.StatusOK, h.templates)
	}))
	mux.HandleFunc("GET /api/v1/pods", h.authed(h.listPods))
	mux.HandleFunc("POST /api/v1/pods", h.authed(h.createPod))
	mux.HandleFunc("GET /api/v1/pods/{id}", h.authed(h.getPod))
	mux.HandleFunc("DELETE /api/v1/pods/{id}", h.authed(h.podAction("delete")))
	for _, a := range []string{"stop", "start", "restart"} {
		mux.HandleFunc("POST /api/v1/pods/{id}/"+a, h.authed(h.podAction(a)))
	}
	mux.HandleFunc("GET /api/v1/pods/{id}/logs", h.authed(h.podLogs))
	mux.HandleFunc("GET /api/v1/pods/{id}/exec", h.authed(h.podExec))
	// Port-forward: the hub refuses undeclared ports with 400 (P1-4 §2).
	mux.HandleFunc("/api/v1/pods/{id}/portforward", h.authed(func(w http.ResponseWriter, r *http.Request, _ *fakeToken) {
		h.actions = append(h.actions, "portforward "+r.URL.RawQuery)
		writeErr(w, http.StatusBadRequest, api.CodeValidation, "port 9999 is not declared by this pod")
	}))
}

func (h *fakeHub) listOffers(w http.ResponseWriter, r *http.Request, _ *fakeToken) {
	h.offerQuery = append(h.offerQuery, r.URL.RawQuery)
	cid := r.URL.Query().Get("clusterId")
	out := []api.GPUOffer{}
	for _, o := range h.offers {
		if cid == "" || o.ClusterID == cid {
			out = append(out, o)
		}
	}
	writeJSONResp(w, http.StatusOK, out)
}

func (h *fakeHub) listPods(w http.ResponseWriter, r *http.Request, _ *fakeToken) {
	h.podListQuery = append(h.podListQuery, r.URL.RawQuery)
	writeJSONResp(w, http.StatusOK, h.pods)
}

func (h *fakeHub) findPod(id string) *api.Pod {
	for i := range h.pods {
		if h.pods[i].ID == id {
			return &h.pods[i]
		}
	}
	return nil
}

func (h *fakeHub) createPod(w http.ResponseWriter, r *http.Request, caller *fakeToken) {
	var req api.CreatePodRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}
	h.created = &req
	p := api.Pod{ID: ids.NewPodID(), OwnerID: caller.user.ID, OwnerName: caller.user.Username, ClusterID: req.ClusterID,
		ClusterName: "gpu-a", Name: req.Name, Template: req.Template, GPUProduct: req.GPUProduct, GPUs: req.GPUs,
		DiskGiB: req.DiskGiB, Model: api.GPUModelH100, Phase: api.PodPending, Desired: api.PodDesiredRunning, CreatedAt: time.Now().UTC()}
	h.pods = append(h.pods, p)
	writeJSONResp(w, http.StatusCreated, p)
}

func (h *fakeHub) getPod(w http.ResponseWriter, r *http.Request, _ *fakeToken) {
	p := h.findPod(r.PathValue("id"))
	if p == nil {
		writeErr(w, http.StatusNotFound, api.CodeNotFound, "pod not found")
		return
	}
	if len(h.podPhases) > 0 {
		p.Phase = h.podPhases[0]
		if p.Phase == api.PodFailed {
			p.Message = "CrashLoopBackOff: exit code 1"
		}
		if len(h.podPhases) > 1 {
			h.podPhases = h.podPhases[1:]
		}
	}
	writeJSONResp(w, http.StatusOK, p)
}

func (h *fakeHub) podAction(action string) func(http.ResponseWriter, *http.Request, *fakeToken) {
	return func(w http.ResponseWriter, r *http.Request, _ *fakeToken) {
		p := h.findPod(r.PathValue("id"))
		if p == nil {
			writeErr(w, http.StatusNotFound, api.CodeNotFound, "pod not found")
			return
		}
		h.actions = append(h.actions, action+" "+p.ID)
		if action == "delete" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSONResp(w, http.StatusOK, p)
	}
}

func (h *fakeHub) podLogs(w http.ResponseWriter, r *http.Request, _ *fakeToken) {
	h.logsQuery = r.URL.RawQuery
	w.Header().Set("Content-Type", "text/plain")
	for _, line := range []string{"line one\n", "line two\n"} {
		_, _ = w.Write([]byte(line))
		w.(http.Flusher).Flush()
	}
}

func (h *fakeHub) podExec(w http.ResponseWriter, r *http.Request, _ *fakeToken) {
	p := h.findPod(r.PathValue("id"))
	switch {
	case p == nil:
		writeErr(w, http.StatusNotFound, api.CodeNotFound, "pod not found")
		return
	case h.execLimited != "":
		w.Header().Set("Retry-After", "30")
		writeErr(w, http.StatusTooManyRequests, h.execLimited, "too many")
		return
	case p.Phase != api.PodRunning:
		writeErr(w, http.StatusConflict, api.CodePodNotRunning, "the pod is not running")
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = c.CloseNow() }()
	h.execQuery = r.URL.RawQuery // authed holds h.mu
	ctx := r.Context()
	ready, _ := json.Marshal(execControl{Type: "ready", Pod: p.Name})
	_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"hello-from-the-future"}`))
	_ = c.Write(ctx, websocket.MessageText, ready)
	if h.execShell != nil {
		fakeExecShell(ctx, c, h.execShell)
		return
	}
	for {
		typ, b, err := c.Read(ctx)
		if err != nil {
			return
		}
		if typ == websocket.MessageText {
			var m execControl
			_ = json.Unmarshal(b, &m)
			if m.Type != "stdin_eof" {
				h.execResizes = append(h.execResizes, m)
				continue
			}
			// Piped input ended: like the hub, close stdin and end with
			// the shell's exit.
			if h.execErrorClose != "" {
				_ = c.Close(websocket.StatusInternalError, h.execErrorClose)
				return
			}
			_ = c.Write(ctx, websocket.MessageBinary, []byte("bye\n"))
			_ = c.Close(websocket.StatusNormalClosure, h.execExitReason)
			return
		}
		h.execInput = append(h.execInput, b...)
		if slices.Contains(b, 0x04) {
			h.execSawCtrlD = true
		}
		_ = c.Write(ctx, websocket.MessageBinary, append([]byte("echo:"), b...))
	}
}

// fakeExecShell relays a piped exec to shell, like the hub: binary frames
// to stdin, stdin_eof closes it, output as binary frames, then a normal
// close with the exit code.
//
// Stdin is lossy on close, as a real container runtime can be: frames reach
// the shell through a slow queue, and stdin_eof drops what is still queued.
func fakeExecShell(ctx context.Context, c *websocket.Conn, shell func(context.Context, io.Reader, io.Writer) int) {
	pr, pw := io.Pipe()
	go func() {
		code := shell(ctx, pr, wsOut{ctx, c})
		_ = pr.CloseWithError(io.ErrClosedPipe)
		_ = c.Close(websocket.StatusNormalClosure, fmt.Sprintf("process exited with code %d", code))
	}()
	queue := make(chan []byte, 4096)
	go func() {
		for b := range queue {
			time.Sleep(time.Millisecond)
			if _, err := pw.Write(b); err != nil {
				break
			}
		}
		for range queue { // drop the rest
		}
	}()
	defer close(queue)
	eof := false
	for {
		typ, b, err := c.Read(ctx)
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if typ == websocket.MessageText {
			var m execControl
			if json.Unmarshal(b, &m) == nil && m.Type == "stdin_eof" && !eof {
				eof = true
				_ = pw.Close()
			}
			continue
		}
		if !eof {
			queue <- b
		}
	}
}

type wsOut struct {
	ctx context.Context
	c   *websocket.Conn
}

func (w wsOut) Write(b []byte) (int, error) {
	if err := w.c.Write(w.ctx, websocket.MessageBinary, b); err != nil {
		return 0, err
	}
	return len(b), nil
}

// addPod adds a Running pod owned by nobody in particular.
func (h *fakeHub) addPod(name string, phase api.PodPhase, ports ...api.PodPort) api.Pod {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := api.Pod{ID: ids.NewPodID(), Name: name, OwnerName: "enduser", ClusterID: ids.NewClusterID(), ClusterName: "gpu-a",
		Model: api.GPUModelH100, GPUs: 1, Phase: phase, Ports: ports, JupyterToken: "tok123", Env: map[string]string{"SECRET": "s3"},
		CreatedAt: time.Now().Add(-90 * time.Minute).UTC()}
	h.pods = append(h.pods, p)
	return p
}

func seedPodCatalog(h *fakeHub) (clusterID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	clusterID = ids.NewClusterID()
	other := ids.NewClusterID()
	h.offers = []api.GPUOffer{
		{ClusterID: clusterID, ClusterName: "gpu-a", Model: api.GPUModelH100, GPUProduct: "NVIDIA-H100-PCIe", GPUMemoryMiB: 81920, CUDA: "12.4", GPUTotal: 2, GPUFree: 1, MaxGPUsPerPod: 1, MaxDiskGiB: 500},
		{ClusterID: clusterID, ClusterName: "gpu-a", Model: api.GPUModelH100, GPUProduct: "NVIDIA-H100-80GB-HBM3", Variant: "80GB HBM3", GPUMemoryMiB: 81920, CUDA: "12.8", GPUTotal: 8, GPUFree: 4, MaxGPUsPerPod: 4, MaxDiskGiB: 500, DiskNodeLocal: true},
		{ClusterID: other, ClusterName: "gpu-b", Model: api.GPUModelA40, GPUProduct: "NVIDIA-A40", GPUMemoryMiB: 46068, CUDA: "12.2", GPUTotal: 4, GPUFree: 4, MaxGPUsPerPod: 4, MaxDiskGiB: 200},
	}
	h.templates = []api.PodTemplate{
		{ID: "jupyter-pytorch", DisplayName: "Jupyter + PyTorch", Image: "quay.io/jupyter/pytorch-notebook:cuda12", MinCUDA: api.CUDAVersion{Major: 12, Minor: 4},
			DefaultDiskGiB: 50, MinDiskGiB: 20, Ports: []api.PodPort{{Port: 8888, Name: "jupyter"}}, Jupyter: true},
		{ID: "custom", DisplayName: "Custom image", DefaultDiskGiB: 50, MinDiskGiB: 10, Custom: true},
	}
	return clusterID
}

// recordPaths records the path of every request the hub gets.
func recordPaths(h *fakeHub) func() []string {
	var mu sync.Mutex
	var paths []string
	next := h.srv.Config.Handler
	h.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		next.ServeHTTP(w, r)
	})
	return func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(paths) }
}

// ---------- tests ----------

func TestPodOffers(t *testing.T) {
	h, te := loggedInUser(t)
	seedPodCatalog(h)
	price := int64(2_500_000)
	h.offers[0].PricePerHourMicros = &price

	res := te.run("", "pod", "offers", "--model", "h100", "--vram-min", "80", "--cuda-min", "12.4", "--cluster", "gpu-a")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "PRICE/GPU-H")
	require.Regexp(t, `NVIDIA-H100-PCIe .*≈ 2\.50 +gpu-a`, res.stdout)
	q := h.offerQuery[len(h.offerQuery)-1]
	require.Contains(t, q, "H100")
	require.Contains(t, q, "81920")
	require.NotContains(t, q, "gpu-a") // a name is filtered here, not sent
	require.Contains(t, res.stdout, "NVIDIA-H100-80GB-HBM3")
	require.Contains(t, res.stdout, "disk is node-local")
	require.NotContains(t, res.stdout, "NVIDIA-A40")

	for _, args := range [][]string{{"--model", "V100"}, {"--cuda-min", "twelve"}, {"--sort", "price"}} {
		res = te.run("", append([]string{"pod", "offers"}, args...)...)
		require.Equal(t, 1, res.code, "%v: %s", args, res.all())
	}
}

func TestPodCreateModelPicksFittingOffer(t *testing.T) {
	h, te := loggedInUser(t)
	cid := seedPodCatalog(h)

	res := te.run("", "pod", "create", "my-pod", "--cluster", "gpu-a", "--model", "H100", "--gpus", "2",
		"--template", "jupyter-pytorch", "--env", "WANDB_MODE=offline", "--port", "6006:tensorboard")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stderr, "Using GPU product NVIDIA-H100-80GB-HBM3")
	r := h.created
	require.NotNil(t, r)
	require.Equal(t, cid, r.ClusterID)
	require.Equal(t, "NVIDIA-H100-80GB-HBM3", r.GPUProduct)
	require.Equal(t, 2, r.GPUs)
	require.Equal(t, 50, r.DiskGiB) // the template's default
	require.Equal(t, map[string]string{"WANDB_MODE": "offline"}, r.Env)
	require.Equal(t, []api.PodPort{{Port: 6006, Name: "tensorboard"}}, r.Ports)
	require.Nil(t, r.Command)
	require.Nil(t, r.Args)
}

func TestPodCreateExactProductAndErrors(t *testing.T) {
	h, te := loggedInUser(t)
	cid := seedPodCatalog(h)

	res := te.run("", "pod", "create", "p1", "--cluster", cid, "--gpu-product", "NVIDIA-H100-PCIe", "--disk", "100",
		"--template", "jupyter-pytorch", "--command", "sleep", "--arg", "infinity", "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, "NVIDIA-H100-PCIe", h.created.GPUProduct)
	require.Equal(t, 100, h.created.DiskGiB)
	require.Equal(t, []string{"sleep"}, h.created.Command)
	require.Nil(t, h.created.Ports)
	require.Contains(t, h.offerQuery[len(h.offerQuery)-1], cid)

	h.created = nil
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--cluster", "gpu-a", "--template", "jupyter-pytorch"}, "exactly one of --gpu-product and --model"},
		{[]string{"--cluster", "gpu-a", "--model", "H100", "--gpu-product", "x", "--template", "jupyter-pytorch"}, "none of the others can be"},
		{[]string{"--cluster", "nope", "--model", "H100", "--template", "jupyter-pytorch"}, "no GPU offers on cluster"},
		{[]string{"--cluster", "gpu-a", "--model", "B200", "--template", "jupyter-pytorch"}, "has no B200 offer"},
		{[]string{"--cluster", "gpu-a", "--model", "H100", "--template", "nope"}, `no template "nope"`},
		{[]string{"--cluster", "gpu-a", "--model", "H100", "--template", "jupyter-pytorch", "--env", "NOEQUALS"}, "want KEY=VALUE"},
		{[]string{"--cluster", "gpu-a", "--model", "H100", "--template", "jupyter-pytorch", "--port", "70000"}, "PORT:name"},
		{[]string{"--cluster", "gpu-a", "--model", "H100", "--template", "jupyter-pytorch", "--disk", "5"}, "diskGiB"},
		{[]string{"--cluster", "gpu-a", "--model", "H100", "--template", "jupyter-pytorch", "--image", "x/y:z"}, "only the custom template"},
	} {
		res := te.run("", append([]string{"pod", "create", "p2"}, tc.args...)...)
		require.Equal(t, 1, res.code, "%v: %s", tc.args, res.all())
		require.Contains(t, res.stderr, tc.want, tc.args)
	}
	require.Nil(t, h.created, "no invalid create reaches the hub")
}

func TestPodCreateWait(t *testing.T) {
	h, te := loggedInUser(t)
	seedPodCatalog(h)
	args := []string{"pod", "create", "w1", "--cluster", "gpu-a", "--model", "H100", "--template", "jupyter-pytorch", "--wait"}

	h.podPhases = []api.PodPhase{api.PodPending, api.PodPulling, api.PodRunning}
	res := te.run("", args...)
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "Pulling")
	require.Contains(t, res.stdout, "is Running")

	h.podPhases = []api.PodPhase{api.PodPending, api.PodFailed}
	args[2] = "w2"
	res = te.run("", args...)
	require.Equal(t, 1, res.code, res.all())
	require.Contains(t, res.stderr, "pod w2 failed: CrashLoopBackOff")

	h.podPhases = []api.PodPhase{api.PodPending}
	args[2] = "w3"
	res = te.run("", append(args, "--timeout", "50ms")...)
	require.Equal(t, 1, res.code, res.all())
	require.Contains(t, res.stderr, "not Running after 50ms")
}

// The create flag names are the portal's CLI preview's: renaming one breaks
// commands users copy from the portal.
func TestPodCreateFlagNames(t *testing.T) {
	a := &app{env: newTestEnv(t).Env}
	cmd := a.newPodCreateCmd()
	for _, n := range podCreateFlagNames {
		require.NotNil(t, cmd.Flags().Lookup(n), n)
	}
	require.Equal(t, []string{"cluster", "gpu-product", "gpus", "disk", "template", "image", "env", "port"}, podCreateFlagNames)
}

func TestPodResolveNameAndID(t *testing.T) {
	h, te := loggedInUser(t)
	p := h.addPod("alpha", api.PodRunning, api.PodPort{Port: 8888, Name: "jupyter"})

	for _, arg := range []string{"alpha", p.ID} {
		res := te.run("", "pod", "get", arg)
		require.Equal(t, 0, res.code, res.all())
		require.Contains(t, res.stdout, p.ID)
		require.Contains(t, res.stdout, "SECRET=***")
		require.NotContains(t, res.stdout, "tok123")
	}
	res := te.run("", "pod", "get", "alpha", "--show-env", "--show-token")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, "SECRET=s3")
	require.Contains(t, res.stdout, "http://localhost:8888/lab?token=tok123")

	res = te.run("", "pod", "get", "nope")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, `no pod named "nope" among your pods: use the pod ID`)
	res = te.run("", "pod", "get", ids.NewPodID())
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "no pod named")
}

func TestPodListAndActions(t *testing.T) {
	h, te := loggedInAdmin(t)
	p := h.addPod("alpha", api.PodRunning)

	res := te.run("", "pod", "list", "--all")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, "all=true", h.podListQuery[len(h.podListQuery)-1])
	require.Contains(t, res.stdout, "OWNER")
	require.Contains(t, res.stdout, "H100×1")
	require.Contains(t, res.stdout, "1h")

	for _, a := range []string{"stop", "start", "restart"} {
		res = te.run("", "pod", a, "alpha")
		require.Equal(t, 0, res.code, res.all())
		require.Contains(t, res.stdout, a+" requested")
	}
	require.Equal(t, []string{"stop " + p.ID, "start " + p.ID, "restart " + p.ID}, h.actions)
}

func TestPodDeleteConfirmation(t *testing.T) {
	h, te := loggedInUser(t)
	p := h.addPod("alpha", api.PodStopped)

	res := te.run("alpha\n", "pod", "delete", "alpha")
	require.Equal(t, 1, res.code, res.all())
	require.Contains(t, res.stderr, "pass --yes")
	require.Empty(t, h.actions)

	res = te.run("", "pod", "delete", "alpha", "--yes")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, []string{"delete " + p.ID}, h.actions)
}

func TestPodLogs(t *testing.T) {
	h, te := loggedInUser(t)
	h.addPod("alpha", api.PodRunning)

	res := te.run("", "pod", "logs", "alpha", "-f", "--tail", "5", "--previous")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, "line one\nline two\n", res.stdout)
	require.Equal(t, "follow=true&previous=true&tailLines=5", h.logsQuery)

	res = te.run("", "pod", "logs", "alpha")
	require.Equal(t, 0, res.code, res.all())
	require.Empty(t, h.logsQuery)
}

func TestPodExec(t *testing.T) {
	h, te := loggedInUser(t)
	h.addPod("alpha", api.PodRunning)
	h.addPod("asleep", api.PodStopped)

	// Piped (spec 13 §10): tty=false → stdin echoed → EOF sends stdin_eof,
	// not Ctrl-D → output until the normal close → exit 0.
	res := te.run("hello", "pod", "exec", "alpha")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, "echo:hellobye\n", res.stdout)
	require.Equal(t, "tty=false", h.execQuery)
	require.False(t, h.execSawCtrlD, "no ^D: stdin_eof ends piped input")
	require.Empty(t, h.execResizes, "no resize without a terminal")

	h.execExitReason = "process exited with code 3"
	res = te.run("echo ok; exit 3\n", "pod", "exec", "alpha")
	require.Equal(t, 3, res.code, res.all())
	h.execExitReason = ""

	h.execErrorClose = "the pod went away"
	res = te.run("hello", "pod", "exec", "alpha")
	require.Equal(t, 1, res.code, res.all())
	require.Contains(t, res.stderr, "the pod went away")
	require.NotContains(t, res.stderr, "exit status")

	res = te.run("", "pod", "exec", "asleep")
	require.Equal(t, 1, res.code, res.all())
	require.Contains(t, res.stderr, "start the pod first: hubctl pod start asleep")

	h.execLimited = api.CodeTooManySessions
	res = te.run("", "pod", "exec", "alpha")
	require.Equal(t, 1, res.code, res.all())
	require.Contains(t, res.stderr, "limit of open pod terminals is reached: close one, or try again in 30 seconds")
	h.execLimited = api.CodeRateLimited
	res = te.run("", "pod", "exec", "alpha")
	require.Equal(t, 1, res.code, res.all())
	require.Contains(t, res.stderr, "rate limiting you; try again in 30 seconds")
	h.execLimited = ""

	res = te.run("", "pod", "exec", "alpha", "--", "nvidia-smi")
	require.Equal(t, 1, res.code, res.all())
	require.Contains(t, res.stderr, "not supported yet")
}

func TestExecClosed(t *testing.T) {
	for _, tc := range []struct {
		code       websocket.StatusCode
		reason     string
		exit       int // 0: nil error
		wantStderr string
	}{
		{websocket.StatusNormalClosure, "", 0, ""},
		{websocket.StatusNormalClosure, "process exited with code 0", 0, ""},
		{websocket.StatusNormalClosure, "process exited with code 3", 3, ""},
		{websocket.StatusNormalClosure, " process exited with code 130 ", 130, ""},
		{websocket.StatusNormalClosure, "process exited with code 255", 255, ""},
		{websocket.StatusNormalClosure, "process exited with code 256", 1, ""},
		{websocket.StatusNormalClosure, "process exited with code -1", 1, ""},
		{websocket.StatusNormalClosure, "process exited with code x", 0, ""},
		{websocket.StatusNormalClosure, "bye", 0, ""},
		{websocket.StatusGoingAway, "", 1, "closed with status 1001"},
		{websocket.StatusInternalError, "process exited with code 3", 1, "process exited with code 3"},
	} {
		var b strings.Builder
		err := execClosed(websocket.CloseError{Code: tc.code, Reason: tc.reason}, &b)
		if tc.exit == 0 {
			require.NoError(t, err, tc.reason)
		} else {
			var exit *ExitError
			require.ErrorAs(t, err, &exit, tc.reason)
			require.Equal(t, tc.exit, exit.Code, tc.reason)
		}
		if tc.wantStderr == "" {
			require.Empty(t, b.String(), tc.reason)
		} else {
			require.Contains(t, b.String(), tc.wantStderr)
		}
	}
	var b strings.Builder
	require.ErrorContains(t, execClosed(context.Canceled, &b), "terminal connection lost")
}

func TestParsePortSpec(t *testing.T) {
	for in, want := range map[string]portSpec{"8888": {8888, 8888}, "18888:8888": {18888, 8888}, ":8888": {0, 8888}, "0:22": {0, 22}} {
		got, err := parsePortSpec(in)
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "0", "x", "70000", "1:70000", "a:80", "80:", "-1:80", "1:2:3"} {
		_, err := parsePortSpec(in)
		require.Error(t, err, in)
	}
}

func TestPortForwardURLAndDeclaredPorts(t *testing.T) {
	specs := []portSpec{{18888, 8888}, {0, 6006}}
	u, err := portForwardURL("https://hub.example", "p-abc", specs)
	require.NoError(t, err)
	require.Equal(t, "https://hub.example/api/v1/pods/p-abc/portforward?ports=8888&ports=6006", u.String())

	p := api.Pod{Name: "alpha", Ports: []api.PodPort{{Port: 8888, Name: "jupyter"}}}
	require.NoError(t, checkDeclaredPorts(p, specs[:1]))
	require.ErrorContains(t, checkDeclaredPorts(p, specs), "does not declare port 6006; its ports: 8888/jupyter")
}

func TestPodPortForwardChecks(t *testing.T) {
	h, te := loggedInUser(t)
	h.addPod("alpha", api.PodRunning, api.PodPort{Port: 8888, Name: "jupyter"})
	h.addPod("asleep", api.PodStopped, api.PodPort{Port: 8888})

	res := te.run("", "pod", "port-forward", "alpha", "9999")
	require.Equal(t, 1, res.code, res.all())
	require.Contains(t, res.stderr, "does not declare port 9999")
	res = te.run("", "pod", "port-forward", "asleep", "8888")
	require.Equal(t, 1, res.code, res.all())
	require.Contains(t, res.stderr, "start the pod first")
	res = te.run("", "pod", "port-forward", "alpha", "x:8888")
	require.Equal(t, 1, res.code, res.all())
	require.Empty(t, h.actions, "nothing dialled")

	// The hub's 400 comes back through client-go, with the ports query sent.
	res = te.run("", "pod", "port-forward", "alpha", ":8888")
	require.Equal(t, 1, res.code, res.all())
	require.NotEmpty(t, h.actions)
	require.Equal(t, "portforward ports=8888", h.actions[0])
}

// No pod command calls /clusters: the user role gets 403 there.
func TestPodUserRoleNeverCallsClusters(t *testing.T) {
	h, te := loggedInUser(t)
	seedPodCatalog(h)
	h.addPod("alpha", api.PodRunning, api.PodPort{Port: 8888})
	paths := recordPaths(h)

	for _, args := range [][]string{
		{"pod", "offers", "--cluster", "gpu-a"},
		{"pod", "templates"},
		{"pod", "create", "c1", "--cluster", "gpu-a", "--model", "H100", "--template", "jupyter-pytorch"},
		{"pod", "list"},
		{"pod", "get", "alpha"},
		{"pod", "stop", "alpha"},
		{"pod", "logs", "alpha"},
		{"pod", "delete", "c1", "--yes"},
	} {
		res := te.run("", args...)
		require.Equal(t, 0, res.code, "%v: %s", args, res.all())
	}
	for _, p := range paths() {
		require.False(t, strings.HasPrefix(p, "/api/v1/clusters"), p)
	}
}

func TestExecURL(t *testing.T) {
	require.Equal(t, "https://hub/api/v1/pods/pod-1/exec", execURL("https://hub", "pod-1", true), "the TTY path is unchanged")
	require.Equal(t, "https://hub/api/v1/pods/pod-1/exec?tty=false", execURL("https://hub", "pod-1", false))
}
