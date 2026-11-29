package cli

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-api/api"
)

// fakeUsage answers GET /api/v1/usage and /usage/export.csv like the hub:
// below admin, another user's userId is 403.
type fakeUsage struct {
	usageQueries []url.Values // every usage or export query received
	usageResp    api.UsageResponse
	usageCSV     string
	usageErr     *api.APIError
	usageStatus  int
}

func (h *fakeHub) registerUsage(mux *http.ServeMux) {
	serve := func(csv bool) http.HandlerFunc {
		return h.authed(func(w http.ResponseWriter, r *http.Request, tok *fakeToken) {
			q := r.URL.Query()
			h.usageQueries = append(h.usageQueries, q)
			if tok.user.Role != api.RoleAdmin {
				if id := q.Get("userId"); id != "" && id != tok.user.ID {
					writeErr(w, http.StatusForbidden, api.CodeForbidden, "only admins can see other users' usage")
					return
				}
			}
			if h.usageErr != nil {
				writeJSONResp(w, h.usageStatus, h.usageErr)
				return
			}
			if csv {
				w.Header().Set("Content-Type", "text/csv; charset=utf-8")
				_, _ = w.Write([]byte(h.usageCSV))
				return
			}
			writeJSONResp(w, http.StatusOK, h.usageResp)
		})
	}
	mux.HandleFunc("GET /api/v1/usage", serve(false))
	mux.HandleFunc("GET /api/v1/usage/export.csv", serve(true))
}

func (h *fakeHub) lastUsageQuery(t *testing.T) url.Values {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	require.NotEmpty(t, h.usageQueries)
	return h.usageQueries[len(h.usageQueries)-1]
}

func TestUsageTable(t *testing.T) {
	h := newFakeHub(t)
	admin := h.addUser("admin", api.RoleAdmin)
	te := newTestEnv(t)
	te.login(t, h, admin)
	day := func(d int) time.Time { return time.Date(2026, 11, d, 0, 0, 0, 0, time.UTC) }
	h.usageResp = api.UsageResponse{
		From: day(23), To: day(30), GroupBy: []api.UsageGroupBy{api.UsageByDay, api.UsageByToken},
		Rows: []api.UsageRow{
			{Day: "2026-11-28", UserID: "u-aaaaaaaaaa", Username: "local:alice", TokenID: "t-aaaaaaaaaa", TokenName: "laptop",
				UsageCounters: api.UsageCounters{Requests: 3, PromptTokens: 30, CompletionTokens: 12, TotalTokens: 42}},
			{Day: "2026-11-28", UserID: "u-aaaaaaaaaa", Username: "local:alice",
				UsageCounters: api.UsageCounters{Requests: 1, Errors: 1, PromptTokens: 5, TotalTokens: 5}},
			{Day: "2026-11-29", UserID: "u-bbbbbbbbbb", TokenID: "t-bbbbbbbbbb",
				UsageCounters: api.UsageCounters{Requests: 2, PromptTokens: 8, CompletionTokens: 8, TotalTokens: 16}},
		},
		Totals: api.UsageCounters{Requests: 6, Errors: 1, PromptTokens: 43, CompletionTokens: 20, TotalTokens: 63},
	}

	res := te.run("", "usage", "--by", "day,token")
	require.Equal(t, 0, res.code, res.all())
	q := h.lastUsageQuery(t)
	require.Equal(t, "day,token", q.Get("groupBy"))
	require.Empty(t, q.Get("from"), "the hub's defaults")
	require.Empty(t, q.Get("to"))
	lines := strings.Split(strings.TrimSpace(res.stdout), "\n")
	require.Equal(t, "Usage 2026-11-23 to 2026-11-29 (UTC)", lines[0])
	require.Regexp(t, `^DAY\s+TOKEN\s+REQUESTS\s+ERRORS\s+INPUT TOKENS\s+OUTPUT TOKENS\s+TOTAL TOKENS$`, lines[1])
	require.Regexp(t, `^2026-11-28\s+local:alice laptop \(t-aaaaaaaaaa\)\s+3\s+0\s+30\s+12\s+42$`, lines[2])
	require.Regexp(t, `^2026-11-28\s+local:alice portal\s+1\s+1\s+5\s+0\s+5$`, lines[3])
	require.Regexp(t, `^2026-11-29\s+u-bbbbbbbbbb t-bbbbbbbbbb \(revoked\)\s+2`, lines[4])
	require.Regexp(t, `^TOTAL\s+6\s+1\s+43\s+20\s+63$`, lines[5])

	res = te.run("", "usage", "-o", "json")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, `"totalTokens": 63`)
}

func TestUsageFlags(t *testing.T) {
	h := newFakeHub(t)
	admin := h.addUser("admin", api.RoleAdmin)
	bob := h.addUser("bob", api.RoleViewer)
	cl := h.addCluster("edge-1")
	ep := h.addEndpoint(cl, "qwen-small", api.PhaseReady)
	te := newTestEnv(t)
	te.login(t, h, admin)

	// A date --to includes that day: hubctl sends the next midnight.
	res := te.run("", "usage", "--from", "2026-11-01", "--to", "2026-11-30", "--by", "endpoint",
		"--endpoint", "edge-1/qwen-small", "--user", "bob", "--model", "qwen")
	require.Equal(t, 0, res.code, res.all())
	q := h.lastUsageQuery(t)
	require.Equal(t, "2026-11-01T00:00:00Z", q.Get("from"))
	require.Equal(t, "2026-12-01T00:00:00Z", q.Get("to"))
	require.Equal(t, "endpoint", q.Get("groupBy"))
	require.Equal(t, ep.ID, q.Get("endpointId"))
	require.Equal(t, bob.ID, q.Get("userId"))
	require.Equal(t, "qwen", q.Get("model"))

	// RFC 3339 times pass through unchanged.
	res = te.run("", "usage", "--from", "2026-11-01T06:00:00+08:00", "--to", "2026-11-02T00:00:00Z")
	require.Equal(t, 0, res.code, res.all())
	q = h.lastUsageQuery(t)
	require.Equal(t, "2026-10-31T22:00:00Z", q.Get("from"))
	require.Equal(t, "2026-11-02T00:00:00Z", q.Get("to"))

	res = te.run("", "usage", "--to", "yesterday")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, `--to "yesterday": want a date`)

	res = te.run("", "usage", "--endpoint", "edge-1/nope")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, `no inference endpoint named "nope"`)

	res = te.run("", "usage", "--user", "nobody")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, `no user with ID or username "nobody"`)

	// -o csv is for usage only.
	h.usageCSV = "day,requests\n2026-11-29,3\n"
	res = te.run("", "usage", "-o", "csv", "--by", "day")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, h.usageCSV, res.stdout)
	require.Equal(t, "day", h.lastUsageQuery(t).Get("groupBy"))
	res = te.run("", "user", "list", "-o", "csv")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "--output must be table or json")
}

// A viewer can name themselves without the admin-only user list; anyone
// else is refused.
func TestUsageViewer(t *testing.T) {
	h := newFakeHub(t)
	h.addUser("admin", api.RoleAdmin)
	vera := h.addUser("vera", api.RoleViewer)
	te := newTestEnv(t)
	te.login(t, h, vera)

	res := te.run("", "usage", "--user", "Vera")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, vera.ID, h.lastUsageQuery(t).Get("userId"))

	res = te.run("", "usage", "--user", "admin")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "only admins can see other users' usage")
}

func TestUsageNotEnabled(t *testing.T) {
	h := newFakeHub(t)
	admin := h.addUser("admin", api.RoleAdmin)
	te := newTestEnv(t)
	te.login(t, h, admin)
	h.usageStatus = http.StatusServiceUnavailable
	h.usageErr = &api.APIError{Error: "usage metering is not enabled", Code: api.CodeMeteringUnavailable}

	res := te.run("", "usage")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "usage metering is not enabled")
	require.Contains(t, res.stderr, "LiteLLM add-on")

	res = te.run("", "usage", "-o", "csv")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, "metering_unavailable")
	require.Empty(t, res.stdout)

	h.usageErr = &api.APIError{Error: `groupBy: "hour" is not one of day, endpoint, model, user, token`, Code: api.CodeValidation}
	h.usageStatus = http.StatusBadRequest
	res = te.run("", "usage", "--by", "hour")
	require.Equal(t, 1, res.code)
	require.Contains(t, res.stderr, `"hour" is not one of`)
}
