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

// fakeBilling is the billing part of fakeHub; guarded by fakeHub.mu.
type fakeBilling struct {
	billingQueries []string // path?query of every billing GET
	billingUsage   api.BillingUsageResponse
	statement      api.Statement
	prices         api.BillingPricesResponse
	priceSet       *api.SetPriceRequest
}

func (h *fakeHub) registerBilling(mux *http.ServeMux) {
	record := func(r *http.Request) { h.billingQueries = append(h.billingQueries, r.URL.Path+"?"+r.URL.RawQuery) }
	mux.HandleFunc("GET /api/v1/billing/usage", h.authed(func(w http.ResponseWriter, r *http.Request, _ *fakeToken) {
		record(r)
		writeJSONResp(w, http.StatusOK, h.billingUsage)
	}))
	mux.HandleFunc("GET /api/v1/billing/usage/export.csv", h.authed(func(w http.ResponseWriter, r *http.Request, _ *fakeToken) {
		record(r)
		w.Header().Set("Content-Type", "text/csv")
		_, _ = w.Write([]byte("month,user\n2026-11,alice\n"))
	}))
	mux.HandleFunc("GET /api/v1/billing/statements", h.authed(func(w http.ResponseWriter, r *http.Request, _ *fakeToken) {
		record(r)
		writeJSONResp(w, http.StatusOK, h.statement)
	}))
	mux.HandleFunc("GET /api/v1/billing/prices", h.authed(func(w http.ResponseWriter, _ *http.Request, t *fakeToken) {
		resp := h.prices
		if t.user.Role != api.RoleAdmin {
			resp.History = nil
		}
		writeJSONResp(w, http.StatusOK, resp)
	}))
	mux.HandleFunc("POST /api/v1/billing/prices", h.authed(func(w http.ResponseWriter, r *http.Request, t *fakeToken) {
		if !h.requireAdmin(w, t) {
			return
		}
		var req api.SetPriceRequest
		if !decode(w, r, &req) {
			return
		}
		h.priceSet = &req
		p := api.BillingPrice{ID: 9, Kind: req.Kind, Model: req.Model, PriceMicros: req.PriceMicros,
			EffectiveFrom: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
		if req.EffectiveFrom != nil {
			p.EffectiveFrom = *req.EffectiveFrom
		}
		writeJSONResp(w, http.StatusCreated, p)
	}))
}

func (h *fakeHub) lastBillingQuery(t *testing.T) (string, url.Values) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	require.NotEmpty(t, h.billingQueries)
	path, raw, _ := strings.Cut(h.billingQueries[len(h.billingQueries)-1], "?")
	q, err := url.ParseQuery(raw)
	require.NoError(t, err)
	return path, q
}

func TestBillingUsage(t *testing.T) {
	h := newFakeHub(t)
	alice := h.addUser("alice", api.RoleUser)
	te := newTestEnv(t)
	te.login(t, h, alice)
	sgt := time.FixedZone("SGT", 8*3600)
	h.billingUsage = api.BillingUsageResponse{
		Currency: "USD", TimeZone: "Asia/Singapore",
		From: time.Date(2026, 11, 1, 0, 0, 0, 0, sgt), To: time.Date(2026, 12, 1, 0, 0, 0, 0, sgt),
		By: []api.BillingGroupBy{api.BillingByMonth, api.BillingByModel},
		Rows: []api.BillingUsageRow{
			{Period: "2026-11", Kind: api.PriceKindDisk, Quantity: 0.5, CostMicros: 50_000},
			{Period: "2026-11", Kind: api.PriceKindGPU, Model: "H100", Quantity: 6, CostMicros: 12_000_000},
			{Period: "2026-11", Kind: api.PriceKindGPU, Model: "A100", Quantity: 1, Unpriced: true},
		},
		TotalCostMicros: 12_050_000,
	}

	res := te.run("", "billing", "usage", "--from", "2026-11-01", "--to", "2026-11-30", "--by", "month,model", "--user", "alice")
	require.Equal(t, 0, res.code, res.all())
	path, q := h.lastBillingQuery(t)
	require.Equal(t, "/api/v1/billing/usage", path)
	require.Equal(t, "2026-11-01", q.Get("from"))
	require.Equal(t, "2026-12-01", q.Get("to"), "a date --to includes that day")
	require.Equal(t, "month,model", q.Get("by"))
	require.Equal(t, alice.ID, q.Get("user"))
	lines := strings.Split(strings.TrimSpace(res.stdout), "\n")
	require.Equal(t, "Billing usage 2026-11-01 00:00:00 to 2026-12-01 00:00:00 (Asia/Singapore), USD", lines[0])
	require.Regexp(t, `^PERIOD\s+MODEL\s+KIND\s+QUANTITY\s+COST\s+NOTES$`, lines[1])
	require.Regexp(t, `^2026-11\s+-\s+disk\s+0\.500 GiB-month\s+0\.05\s+-$`, lines[2])
	require.Regexp(t, `^2026-11\s+H100\s+gpu\s+6\.000 GPU-h\s+12\.00\s+-$`, lines[3])
	require.Regexp(t, `^2026-11\s+A100\s+gpu\s+1\.000 GPU-h\s+0\.00\s+partly unpriced$`, lines[4])
	require.Regexp(t, `^TOTAL\s+12\.05$`, lines[5])

	res = te.run("", "billing", "usage", "-o", "csv", "--kind", "gpu")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, "month,user\n2026-11,alice\n", res.stdout)
	path, q = h.lastBillingQuery(t)
	require.Equal(t, "/api/v1/billing/usage/export.csv", path)
	require.Equal(t, "gpu", q.Get("kind"))
	require.Empty(t, q.Get("from"), "the hub's defaults")

	res = te.run("", "billing", "usage", "--to", "Nov 30")
	require.NotEqual(t, 0, res.code)
	require.Contains(t, res.stderr, `--to "Nov 30"`)
	res = te.run("", "billing", "statement", "-o", "csv")
	require.NotEqual(t, 0, res.code, "csv only for usage")
}

func TestBillingStatement(t *testing.T) {
	h := newFakeHub(t)
	admin := h.addUser("admin", api.RoleAdmin)
	te := newTestEnv(t)
	te.login(t, h, admin)
	h.statement = api.Statement{Month: "2026-11", Currency: "USD", TimeZone: "Asia/Singapore", Final: true, TotalCents: 1230,
		Users: []api.StatementLine{
			{UserID: "u-aaaaaaaaaa", UserName: "alice", BillingCode: "CS-42", GPUCents: 1200, DiskCents: 30, TotalCents: 1230},
			{UserID: "u-bbbbbbbbbb", UserName: "bob", Unpriced: true},
		}}
	res := te.run("", "billing", "statement", "--month", "2026-11")
	require.Equal(t, 0, res.code, res.all())
	_, q := h.lastBillingQuery(t)
	require.Equal(t, "2026-11", q.Get("month"))
	lines := strings.Split(strings.TrimSpace(res.stdout), "\n")
	require.Equal(t, "Statement 2026-11 (final, Asia/Singapore), USD", lines[0])
	require.Regexp(t, `^alice\s+CS-42\s+12\.00\s+0\.30\s+12\.30\s+-$`, lines[2])
	require.Regexp(t, `^bob\s+-\s+0\.00\s+0\.00\s+0\.00\s+partly unpriced$`, lines[3])
	require.Regexp(t, `^TOTAL\s+12\.30$`, lines[4])

	res = te.run("", "billing", "statement", "--month", "11/2026")
	require.NotEqual(t, 0, res.code)
	require.Contains(t, res.stderr, "want YYYY-MM")
}

func TestBillingPrices(t *testing.T) {
	h := newFakeHub(t)
	admin := h.addUser("admin", api.RoleAdmin)
	alice := h.addUser("alice", api.RoleUser)
	eff := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cur := []api.BillingPrice{
		{ID: 2, Kind: api.PriceKindDisk, PriceMicros: 100_000, EffectiveFrom: eff},
		{ID: 1, Kind: api.PriceKindGPU, Model: "H100", PriceMicros: 2_500_000, EffectiveFrom: eff},
	}
	up := []api.BillingPrice{{ID: 3, Kind: api.PriceKindGPU, Model: "H100", PriceMicros: 3_000_000, EffectiveFrom: eff.AddDate(1, 0, 0)}}
	h.prices = api.BillingPricesResponse{Currency: "USD", Current: cur, Upcoming: up, History: append(append([]api.BillingPrice{}, cur...), up...)}

	te := newTestEnv(t)
	te.login(t, h, alice)
	res := te.run("", "billing", "prices")
	require.Equal(t, 0, res.code, res.all())
	lines := strings.Split(strings.TrimSpace(res.stdout), "\n")
	require.Len(t, lines, 4)
	require.Regexp(t, `^disk\s+-\s+0\.10 USD\s+GiB-month\s+2026-01-01T00:00:00Z\s+current$`, lines[1])
	require.Regexp(t, `^gpu\s+H100\s+2\.50 USD\s+GPU-hour\s+2026-01-01T00:00:00Z\s+current$`, lines[2])
	require.Regexp(t, `^gpu\s+H100\s+3\.00 USD\s+GPU-hour\s+2027-01-01T00:00:00Z\s+upcoming$`, lines[3])
	res = te.run("", "billing", "prices", "--history")
	require.NotEqual(t, 0, res.code)
	require.Contains(t, res.stderr, "only admins")
	res = te.run("", "billing", "prices", "set", "disk", "0.2")
	require.NotEqual(t, 0, res.code, "admins only: the hub says 403")

	te = newTestEnv(t)
	te.login(t, h, admin)
	res = te.run("", "billing", "prices", "--history")
	require.Equal(t, 0, res.code, res.all())
	require.Len(t, strings.Split(strings.TrimSpace(res.stdout), "\n"), 4)

	res = te.run("", "billing", "prices", "set", "gpu", "h100", "2.75")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, &api.SetPriceRequest{Kind: api.PriceKindGPU, Model: "H100", PriceMicros: 2_750_000}, h.priceSet)
	require.Equal(t, "H100 price set to 2.75, effective 2026-12-01T00:00:00Z\n", res.stdout)

	res = te.run("", "billing", "prices", "set", "disk", "0.000001", "--from", "2027-01-01T00:00:00+08:00")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, int64(1), h.priceSet.PriceMicros)
	require.True(t, h.priceSet.EffectiveFrom.Equal(time.Date(2026, 12, 31, 16, 0, 0, 0, time.UTC)))

	for _, args := range [][]string{
		{"set", "gpu", "2.50"}, {"set", "disk", "H100", "1"}, {"set", "cpu", "1"},
		{"set", "disk", "1.0000001"}, {"set", "disk", "-1"}, {"set", "disk", "1", "--from", "tomorrow"},
	} {
		res = te.run("", append([]string{"billing", "prices"}, args...)...)
		require.NotEqual(t, 0, res.code, args)
	}
}

func TestUserUpdateBillingCode(t *testing.T) {
	h := newFakeHub(t)
	admin := h.addUser("admin", api.RoleAdmin)
	h.addUser("alice", api.RoleUser)
	te := newTestEnv(t)
	te.login(t, h, admin)
	res := te.run("", "user", "update", "alice", "--billing-code", "CS-42")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, "CS-42", h.userByName("alice").BillingCode)
	res = te.run("", "user", "update", "alice", "--billing-code", "")
	require.Equal(t, 0, res.code, res.all())
	require.Empty(t, h.userByName("alice").BillingCode)
}
