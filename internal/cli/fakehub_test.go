package cli

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-api/api"
)

// fakeHub is an in-memory hub API over TLS (httptest.NewTLSServer) with the
// routes and error codes hubctl uses (spec 09 §7.1, doc 10 §11).
type fakeHub struct {
	srv    *httptest.Server
	caFile string // the test server's CA, PEM

	mu          sync.Mutex
	providers   []api.ProviderInfo
	users       []*fakeUser
	tokens      []*fakeToken
	sessions    map[string]*fakeUser
	clusters    []api.Cluster
	nextID      int
	rateLimited bool
	beforeToken func() // called, with mu held, at the start of POST /auth/token
	caRequired  bool
	// connectAfter makes GET /clusters/{id} report Connected from that many polls on.
	connectAfter int
	polls        int
	// passwordOrigins records the Origin of every POST /auth/password and /auth/logout.
	passwordOrigins []string
	logouts         int
	// bearerSeen records every bearer token the hub received.
	bearerSeen []string

	fakeInference // runtimes and inference endpoints, inference_test.go
	fakeUsage     // usage answers, usage_test.go
	fakePods      // GPU pods, pod_test.go
	fakeBilling   // billing, billing_test.go
	fakeExternal  // external endpoints, external_test.go
}

type fakeUser struct {
	api.User
	password string
}

type fakeToken struct {
	api.APIToken
	secret string
	user   *fakeUser
}

func newFakeHub(t *testing.T) *fakeHub {
	t.Helper()
	h := &fakeHub{
		providers: []api.ProviderInfo{{ID: "local", Type: "local", DisplayName: "Local accounts"}},
		sessions:  map[string]*fakeUser{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/auth/providers", h.listProviders)
	mux.HandleFunc("POST /api/v1/auth/token", h.createTokenWithPassword)
	mux.HandleFunc("POST /api/v1/auth/login", h.login)
	mux.HandleFunc("POST /api/v1/auth/password", h.session(h.changePassword))
	mux.HandleFunc("POST /api/v1/auth/logout", h.session(h.logout))
	mux.HandleFunc("GET /api/v1/auth/me", h.authed(h.me))
	mux.HandleFunc("GET /api/v1/tokens", h.authed(h.listTokens))
	mux.HandleFunc("POST /api/v1/tokens", h.authed(h.createToken))
	mux.HandleFunc("DELETE /api/v1/tokens/{id}", h.authed(h.revokeToken))
	mux.HandleFunc("GET /api/v1/admin/tokens", h.authed(h.listAllTokens))
	mux.HandleFunc("GET /api/v1/users", h.authed(h.listUsers))
	mux.HandleFunc("POST /api/v1/users", h.authed(h.createUser))
	mux.HandleFunc("PATCH /api/v1/users/{id}", h.authed(h.updateUser))
	mux.HandleFunc("POST /api/v1/users/{id}/reset-password", h.authed(h.resetPassword))
	mux.HandleFunc("DELETE /api/v1/users/{id}", h.authed(h.deleteUser))
	mux.HandleFunc("GET /api/v1/clusters", h.authed(h.listClusters))
	mux.HandleFunc("POST /api/v1/clusters", h.authed(h.createCluster))
	mux.HandleFunc("GET /api/v1/clusters/{id}", h.authed(h.getCluster))
	mux.HandleFunc("DELETE /api/v1/clusters/{id}", h.authed(h.deleteCluster))
	mux.HandleFunc("GET /api/v1/system/ca", h.authed(h.systemCA))
	h.registerInference(mux)
	h.registerUsage(mux)
	h.registerPods(mux)
	h.registerBilling(mux)
	h.registerExternal(mux)
	h.srv = httptest.NewTLSServer(mux)
	t.Cleanup(h.srv.Close)

	h.caFile = filepath.Join(t.TempDir(), "ca.pem")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: h.srv.Certificate().Raw})
	require.NoError(t, os.WriteFile(h.caFile, caPEM, 0o600))
	return h
}

// addUser adds a local user with a generated password and returns it.
func (h *fakeHub) addUser(username string, role api.Role) *fakeUser {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.addUserLocked(username, role, "")
}

func (h *fakeHub) addUserLocked(username string, role api.Role, password string) *fakeUser {
	if password == "" {
		password = "pw-" + rand.Text()
	}
	u := &fakeUser{User: api.User{
		ID: h.id("u-"), ProviderID: "local", Username: username, Role: role, CreatedAt: time.Now().UTC(),
	}, password: password}
	h.users = append(h.users, u)
	return u
}

// addToken gives u an API token and returns its secret.
func (h *fakeHub) addToken(u *fakeUser, name string) *fakeToken {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.addTokenLocked(u, name)
}

func (h *fakeHub) addTokenLocked(u *fakeUser, name string) *fakeToken {
	secret := "hub_pat_" + rand.Text() + rand.Text()[:14]
	exp := time.Now().Add(720 * time.Hour).UTC()
	tok := &fakeToken{APIToken: api.APIToken{
		ID: h.id("t-"), Name: name, Prefix: secret[8:20], ExpiresAt: &exp, CreatedAt: time.Now().UTC(), UserID: u.ID,
	}, secret: secret, user: u}
	h.tokens = append(h.tokens, tok)
	return tok
}

func (h *fakeHub) addCluster(name string) api.Cluster {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := api.Cluster{ID: h.id("c-"), Name: name, Status: api.ClusterPending, CreatedAt: time.Now().UTC()}
	h.clusters = append(h.clusters, c)
	return c
}

func (h *fakeHub) id(prefix string) string {
	h.nextID++
	return fmt.Sprintf("%s%010d", prefix, h.nextID)
}

func (h *fakeHub) userByName(name string) *fakeUser {
	for _, u := range h.users {
		if u.Username == name {
			return u
		}
	}
	return nil
}

func (h *fakeHub) tokenNames(u *fakeUser) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var names []string
	for _, t := range h.tokens {
		if t.user == u {
			names = append(names, t.Name)
		}
	}
	return names
}

func writeJSONResp(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSONResp(w, status, api.APIError{Error: msg, Code: code})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, api.CodeValidation, "invalid JSON")
		return false
	}
	return true
}

// authed resolves the bearer token like the hub's authenticate middleware.
func (h *fakeHub) authed(next func(http.ResponseWriter, *http.Request, *fakeToken)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		secret, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if ok {
			h.bearerSeen = append(h.bearerSeen, secret)
		}
		for _, t := range h.tokens {
			if ok && t.secret == secret {
				next(w, r, t)
				return
			}
		}
		writeErr(w, http.StatusUnauthorized, api.CodeUnauthenticated, "authentication required")
	}
}

// session resolves the session cookie and enforces the Origin check (doc 10 §6).
func (h *fakeHub) session(next func(http.ResponseWriter, *http.Request, *fakeUser, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.passwordOrigins = append(h.passwordOrigins, r.Header.Get("Origin"))
		if r.Header.Get("Authorization") != "" {
			writeErr(w, http.StatusForbidden, api.CodeForbidden, "this needs a browser session, not an API token")
			return
		}
		ck, err := r.Cookie("hub_session")
		u := h.sessions[cookieValue(ck, err)]
		if u == nil {
			writeErr(w, http.StatusUnauthorized, api.CodeUnauthenticated, "authentication required")
			return
		}
		if r.Header.Get("Origin") != h.srv.URL {
			writeErr(w, http.StatusForbidden, api.CodeCSRF, "cross-site request refused")
			return
		}
		next(w, r, u, ck.Value)
	}
}

func cookieValue(c *http.Cookie, err error) string {
	if err != nil {
		return ""
	}
	return c.Value
}

func (h *fakeHub) checkLogin(w http.ResponseWriter, req api.LoginRequest) *fakeUser {
	if h.rateLimited {
		w.Header().Set("Retry-After", "42")
		writeErr(w, http.StatusTooManyRequests, api.CodeRateLimited, "too many login attempts")
		return nil
	}
	u := h.userByName(api.NormalizeUsername(req.Username))
	if (req.Provider != "" && req.Provider != "local") || u == nil || u.password != req.Password {
		writeErr(w, http.StatusUnauthorized, api.CodeInvalidCredentials, "invalid username or password")
		return nil
	}
	return u
}

func (h *fakeHub) listProviders(w http.ResponseWriter, _ *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	writeJSONResp(w, http.StatusOK, h.providers)
}

func (h *fakeHub) createTokenWithPassword(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.beforeToken != nil {
		h.beforeToken()
	}
	var req api.CreateTokenWithPasswordRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}
	u := h.checkLogin(w, req.LoginRequest)
	if u == nil {
		return
	}
	if u.MustChangePassword {
		writeErr(w, http.StatusForbidden, api.CodePasswordChangeRequired, "you must change your password in the portal before creating API tokens")
		return
	}
	h.createTokenFor(w, u, req.TokenName)
}

func (h *fakeHub) createTokenFor(w http.ResponseWriter, u *fakeUser, name string) {
	for _, t := range h.tokens {
		if t.user == u && t.Name == name {
			writeErr(w, http.StatusConflict, api.CodeConflict, fmt.Sprintf("you already have a token named %q", name))
			return
		}
	}
	tok := h.addTokenLocked(u, name)
	pub := tok.APIToken
	pub.UserID = ""
	writeJSONResp(w, http.StatusCreated, api.CreateTokenResponse{Token: pub, Secret: tok.secret})
}

func (h *fakeHub) login(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var req api.LoginRequest
	if !decode(w, r, &req) {
		return
	}
	u := h.checkLogin(w, req)
	if u == nil {
		return
	}
	id := rand.Text()
	h.sessions[id] = u
	http.SetCookie(w, &http.Cookie{Name: "hub_session", Value: id, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	writeJSONResp(w, http.StatusOK, api.LoginResponse{User: u.User})
}

func (h *fakeHub) changePassword(w http.ResponseWriter, r *http.Request, u *fakeUser, _ string) {
	var req api.ChangePasswordRequest
	if !decode(w, r, &req) {
		return
	}
	if req.CurrentPassword != u.password {
		writeErr(w, http.StatusUnauthorized, api.CodeInvalidCredentials, "invalid username or password")
		return
	}
	if len(req.NewPassword) < 12 {
		writeErr(w, http.StatusBadRequest, api.CodeValidation, "newPassword: must be at least 12 characters")
		return
	}
	u.password, u.MustChangePassword = req.NewPassword, false
	w.WriteHeader(http.StatusNoContent)
}

func (h *fakeHub) logout(w http.ResponseWriter, _ *http.Request, _ *fakeUser, id string) {
	delete(h.sessions, id)
	h.logouts++
	w.WriteHeader(http.StatusNoContent)
}

func (h *fakeHub) me(w http.ResponseWriter, _ *http.Request, t *fakeToken) {
	writeJSONResp(w, http.StatusOK, t.user.User)
}

func (h *fakeHub) listTokens(w http.ResponseWriter, _ *http.Request, caller *fakeToken) {
	out := []api.APIToken{}
	for _, t := range h.tokens {
		if t.user == caller.user {
			pub := t.APIToken
			pub.UserID = ""
			out = append(out, pub)
		}
	}
	writeJSONResp(w, http.StatusOK, out)
}

func (h *fakeHub) listAllTokens(w http.ResponseWriter, _ *http.Request, caller *fakeToken) {
	if caller.user.Role != api.RoleAdmin {
		writeErr(w, http.StatusForbidden, api.CodeForbidden, "this needs the admin role")
		return
	}
	out := []api.APIToken{}
	for _, t := range h.tokens {
		out = append(out, t.APIToken)
	}
	writeJSONResp(w, http.StatusOK, out)
}

func (h *fakeHub) createToken(w http.ResponseWriter, r *http.Request, caller *fakeToken) {
	var req api.CreateTokenRequest
	if !decode(w, r, &req) {
		return
	}
	h.createTokenFor(w, caller.user, req.Name)
}

func (h *fakeHub) revokeToken(w http.ResponseWriter, r *http.Request, caller *fakeToken) {
	for i, t := range h.tokens {
		if t.ID == r.PathValue("id") && (t.user == caller.user || caller.user.Role == api.RoleAdmin) {
			h.tokens = append(h.tokens[:i], h.tokens[i+1:]...)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	writeErr(w, http.StatusNotFound, api.CodeNotFound, "token not found")
}

func (h *fakeHub) requireAdmin(w http.ResponseWriter, caller *fakeToken) bool {
	if caller.user.Role != api.RoleAdmin {
		writeErr(w, http.StatusForbidden, api.CodeForbidden, "this needs the admin role")
		return false
	}
	return true
}

func (h *fakeHub) listUsers(w http.ResponseWriter, _ *http.Request, caller *fakeToken) {
	if !h.requireAdmin(w, caller) {
		return
	}
	out := []api.User{}
	for _, u := range h.users {
		out = append(out, u.User)
	}
	writeJSONResp(w, http.StatusOK, out)
}

func (h *fakeHub) createUser(w http.ResponseWriter, r *http.Request, caller *fakeToken) {
	if !h.requireAdmin(w, caller) {
		return
	}
	var req api.CreateUserRequest
	if !decode(w, r, &req) {
		return
	}
	if h.userByName(req.Username) != nil {
		writeErr(w, http.StatusConflict, api.CodeConflict, "user exists")
		return
	}
	u := h.addUserLocked(req.Username, req.Role, req.TemporaryPassword)
	u.MustChangePassword = true
	u.DisplayName, u.Email = req.DisplayName, req.Email
	writeJSONResp(w, http.StatusCreated, api.CreateUserResponse{User: u.User, TemporaryPassword: u.password})
}

func (h *fakeHub) findUser(w http.ResponseWriter, r *http.Request) *fakeUser {
	for _, u := range h.users {
		if u.ID == r.PathValue("id") {
			return u
		}
	}
	writeErr(w, http.StatusNotFound, api.CodeNotFound, "user not found")
	return nil
}

func (h *fakeHub) updateUser(w http.ResponseWriter, r *http.Request, caller *fakeToken) {
	if !h.requireAdmin(w, caller) {
		return
	}
	u := h.findUser(w, r)
	if u == nil {
		return
	}
	var req api.UpdateUserRequest
	if !decode(w, r, &req) {
		return
	}
	if u == caller.user && req.Role != nil && *req.Role != api.RoleAdmin {
		writeErr(w, http.StatusConflict, api.CodeLastAdmin, "this would leave no enabled local admin")
		return
	}
	if req.Role != nil {
		u.Role = *req.Role
	}
	if req.Disabled != nil {
		u.Disabled = *req.Disabled
	}
	if req.BillingCode != nil {
		u.BillingCode = *req.BillingCode
	}
	writeJSONResp(w, http.StatusOK, u.User)
}

func (h *fakeHub) resetPassword(w http.ResponseWriter, r *http.Request, caller *fakeToken) {
	if !h.requireAdmin(w, caller) {
		return
	}
	u := h.findUser(w, r)
	if u == nil {
		return
	}
	u.password, u.MustChangePassword = "pw-"+rand.Text(), true
	writeJSONResp(w, http.StatusOK, api.ResetPasswordResponse{TemporaryPassword: u.password})
}

func (h *fakeHub) deleteUser(w http.ResponseWriter, r *http.Request, caller *fakeToken) {
	if !h.requireAdmin(w, caller) {
		return
	}
	u := h.findUser(w, r)
	if u == nil {
		return
	}
	for i, x := range h.users {
		if x == u {
			h.users = append(h.users[:i], h.users[i+1:]...)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *fakeHub) listClusters(w http.ResponseWriter, _ *http.Request, caller *fakeToken) {
	if caller.user.Role == api.RoleUser {
		writeErr(w, http.StatusForbidden, api.CodeForbidden, "your role (user) may not view clusters and endpoints")
		return
	}
	out := append([]api.Cluster{}, h.clusters...)
	writeJSONResp(w, http.StatusOK, out)
}

func (h *fakeHub) createCluster(w http.ResponseWriter, r *http.Request, caller *fakeToken) {
	if !h.requireAdmin(w, caller) {
		return
	}
	var req api.CreateClusterRequest
	if !decode(w, r, &req) {
		return
	}
	for _, c := range h.clusters {
		if c.Name == req.Name {
			writeErr(w, http.StatusConflict, api.CodeConflict, fmt.Sprintf("a cluster named %q already exists", req.Name))
			return
		}
	}
	c := api.Cluster{ID: h.id("c-"), Name: req.Name, Status: api.ClusterPending, CreatedAt: time.Now().UTC()}
	h.clusters = append(h.clusters, c)
	agentToken := hex.EncodeToString([]byte(rand.Text()))
	installURL := h.srv.URL + "/api/v1/clusters/" + c.ID + "/install.yaml?token=" + agentToken
	cmd := "curl -fsSL '" + installURL + "' | kubectl apply -f -"
	if h.caRequired {
		cmd = "curl -fsSL --cacert gpucloud-ca.pem '" + installURL + "' | kubectl apply -f -"
	}
	writeJSONResp(w, http.StatusCreated, api.CreateClusterResponse{
		Cluster: c, Token: agentToken, InstallURL: installURL, InstallCommand: cmd, CARequired: h.caRequired,
	})
}

func (h *fakeHub) getCluster(w http.ResponseWriter, r *http.Request, _ *fakeToken) {
	for i, c := range h.clusters {
		if c.ID == r.PathValue("id") {
			h.polls++
			if h.connectAfter > 0 && h.polls >= h.connectAfter {
				h.clusters[i].Status = api.ClusterConnected
			}
			writeJSONResp(w, http.StatusOK, h.clusters[i])
			return
		}
	}
	writeErr(w, http.StatusNotFound, api.CodeNotFound, "cluster not found")
}

func (h *fakeHub) deleteCluster(w http.ResponseWriter, r *http.Request, caller *fakeToken) {
	if !h.requireAdmin(w, caller) {
		return
	}
	for i, c := range h.clusters {
		if c.ID == r.PathValue("id") {
			h.clusters = append(h.clusters[:i], h.clusters[i+1:]...)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	writeErr(w, http.StatusNotFound, api.CodeNotFound, "cluster not found")
}

func (h *fakeHub) systemCA(w http.ResponseWriter, _ *http.Request, _ *fakeToken) {
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: h.srv.Certificate().Raw})
	sum := sha256.Sum256(pemBytes)
	writeJSONResp(w, http.StatusOK, api.SystemCA{PEM: string(pemBytes), SHA256: hex.EncodeToString(sum[:])})
}

// ---------- running hubctl in tests ----------

// testEnv is a hubctl environment with a private config file and scripted
// password prompts.
type testEnv struct {
	*Env
	vars      map[string]string
	passwords []string
	prompts   []string
	kubectl   func(args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	te := &testEnv{vars: map[string]string{}}
	te.Env = &Env{
		Getenv:     func(k string) string { return te.vars[k] },
		ConfigPath: filepath.Join(t.TempDir(), "hubctl", "config.json"),
		ReadPassword: func(prompt string) (string, error) {
			te.prompts = append(te.prompts, prompt)
			if len(te.passwords) == 0 {
				return "", errNoTerminal
			}
			p := te.passwords[0]
			te.passwords = te.passwords[1:]
			return p, nil
		},
		Hostname: func() (string, error) { return "testhost", nil },
		RunKubectl: func(args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
			if te.kubectl == nil {
				t.Fatal("unexpected kubectl run")
			}
			return te.kubectl(args, stdin, stdout, stderr)
		},
		PollInterval: 5 * time.Millisecond,
	}
	return te
}

type result struct {
	code           int
	stdout, stderr string
}

func (r result) all() string { return r.stdout + r.stderr }

func (te *testEnv) run(stdin string, args ...string) result {
	var out, errb bytes.Buffer
	code := run(te.Env, args, strings.NewReader(stdin), &out, &errb)
	return result{code: code, stdout: out.String(), stderr: errb.String()}
}

// login logs u in with --password-stdin and requires success.
func (te *testEnv) login(t *testing.T, h *fakeHub, u *fakeUser, extra ...string) result {
	t.Helper()
	args := append([]string{"login", "--hub", h.srv.URL, "--ca-file", h.caFile, "--username", u.Username, "--password-stdin"}, extra...)
	res := te.run(u.password+"\n", args...)
	require.Equal(t, 0, res.code, res.all())
	return res
}

func (te *testEnv) config(t *testing.T) Config {
	t.Helper()
	c, err := loadConfig(te.ConfigPath)
	require.NoError(t, err)
	return c
}
