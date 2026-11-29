package cli

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/version"
)

// newUsageCmd is hubctl usage (spec 12 §5): token usage from the hub's
// LiteLLM add-on, per UTC day.
func (a *app) newUsageCmd() *cobra.Command {
	var from, to, by, endpoint, user, model string
	cmd := &cobra.Command{
		Use:   "usage",
		Short: "Show token usage of inference calls",
		Long: "Show the input and output tokens of inference calls, per UTC day, from the hub's\n" +
			"LiteLLM metering add-on. Viewers and operators see their own usage; admins see\n" +
			"everyone's and can pick a user with --user.\n\n" +
			"--from and --to take a date (2026-11-29) or an RFC 3339 time. A date --to\n" +
			"includes that day: hubctl sends the next midnight, as the API's to is exclusive.\n" +
			"Without them: today and the 6 days before.\n\n" +
			"Failed calls count as errors and carry LiteLLM's estimated input tokens. New calls\n" +
			"show up about 10 seconds later.",
		Example: "  hubctl usage\n" +
			"  hubctl usage --from 2026-11-01 --to 2026-11-30 --by endpoint\n" +
			"  hubctl usage --by token --endpoint edge-1/qwen-small\n" +
			"  hubctl usage --by day,user -o csv > usage.csv",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			ctx := ctxOf(cmd)
			q, err := usageValues(ctx, c, from, to, by, endpoint, user, model)
			if err != nil {
				return err
			}
			if a.output == "csv" {
				return c.getRaw(ctx, "/api/v1/usage/export.csv?"+q.Encode(), "text/csv", cmd.OutOrStdout())
			}
			var resp api.UsageResponse
			if err := c.get(ctx, "/api/v1/usage?"+q.Encode(), &resp); err != nil {
				if isHubCode(err, api.CodeMeteringUnavailable) {
					return fmt.Errorf("%w\nusage needs the hub's LiteLLM add-on: see hubctl's README or ask an administrator", err)
				}
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), resp)
			}
			return printUsage(cmd.OutOrStdout(), resp)
		},
	}
	f := cmd.Flags()
	f.StringVar(&from, "from", "", "first day (2026-11-01) or RFC 3339 time; default: 6 days before --to")
	f.StringVar(&to, "to", "", "last day, included (2026-11-30), or an exclusive RFC 3339 time; default: today")
	f.StringVar(&by, "by", "day", "group by day, endpoint, model, user or token, or day plus one of them (day,endpoint)")
	f.StringVar(&endpoint, "endpoint", "", "only this endpoint: an ID or <cluster>/<name>")
	f.StringVar(&user, "user", "", "only this user: a username or ID (admins; others can name only themselves)")
	f.StringVar(&model, "model", "", "only this served model name")
	return cmd
}

// usageValues builds the query of GET /api/v1/usage from the flags.
func usageValues(ctx context.Context, c *Client, from, to, by, endpoint, user, model string) (url.Values, error) {
	q := api.UsageQuery{Model: model}
	var err error
	if q.From, err = parseUsageFlag("--from", from, false); err != nil {
		return nil, err
	}
	if q.To, err = parseUsageFlag("--to", to, true); err != nil {
		return nil, err
	}
	for g := range strings.SplitSeq(by, ",") {
		if g = strings.TrimSpace(g); g != "" {
			q.GroupBy = append(q.GroupBy, api.UsageGroupBy(g))
		}
	}
	if endpoint != "" {
		ep, err := resolveEndpoint(ctx, c, endpoint)
		if err != nil {
			return nil, err
		}
		q.EndpointID = ep.ID
	}
	if user != "" {
		if q.UserID, err = resolveUsageUser(ctx, c, user); err != nil {
			return nil, err
		}
	}
	return q.Values(), nil // the hub checks the rest (spec 12 §4)
}

// parseUsageFlag reads a date or RFC 3339 time. A date --to (end) means
// through the end of that day: the next midnight UTC.
func parseUsageFlag(flag, s string, end bool) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	t, err := time.Parse(api.UsageDayFormat, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s %q: want a date (2026-11-29) or an RFC 3339 time (2026-11-29T00:00:00Z)", flag, s)
	}
	if end {
		t = t.AddDate(0, 0, 1)
	}
	return t, nil
}

// resolveUsageUser finds a user's ID: yourself without needing admin, anyone
// else through the admin user list.
func resolveUsageUser(ctx context.Context, c *Client, arg string) (string, error) {
	var me api.User
	if err := c.get(ctx, "/api/v1/auth/me", &me); err != nil {
		return "", err
	}
	if arg == me.ID || api.NormalizeUsername(arg) == me.Username {
		return me.ID, nil
	}
	u, err := resolveUser(ctx, c, arg)
	if isHubStatus(err, http.StatusForbidden) {
		return "", fmt.Errorf("only admins can see other users' usage")
	}
	if err != nil {
		return "", err
	}
	return u.ID, nil
}

// printUsage prints the rows as a table with the group columns, the
// counters and a total line.
func printUsage(w io.Writer, r api.UsageResponse) error {
	has := func(g api.UsageGroupBy) bool { return api.UsageQuery{GroupBy: r.GroupBy}.Has(g) }
	var header []string
	for _, g := range api.UsageGroupBys {
		if has(g) {
			header = append(header, strings.ToUpper(string(g)))
		}
	}
	printf(w, "Usage %s to %s (UTC)\n", r.From.Format(api.UsageDayFormat), r.To.AddDate(0, 0, -1).Format(api.UsageDayFormat))
	t := newTable(w, append(header, "REQUESTS", "ERRORS", "INPUT TOKENS", "OUTPUT TOKENS", "TOTAL TOKENS")...)
	counters := func(c api.UsageCounters) []string {
		return []string{fmtInt(c.Requests), fmtInt(c.Errors), fmtInt(c.PromptTokens), fmtInt(c.CompletionTokens), fmtInt(c.TotalTokens)}
	}
	for _, row := range r.Rows {
		var cols []string
		for _, g := range api.UsageGroupBys {
			if has(g) {
				cols = append(cols, usageCell(row, g))
			}
		}
		t.row(append(cols, counters(row.UsageCounters)...)...)
	}
	total := make([]string, len(header))
	if len(total) > 0 {
		total[0] = "TOTAL"
	}
	t.row(append(total, counters(r.Totals)...)...)
	return t.flush()
}

// usageCell shows a row's group value: names where the hub knows them.
func usageCell(r api.UsageRow, g api.UsageGroupBy) string {
	switch g {
	case api.UsageByDay:
		return r.Day
	case api.UsageByEndpoint:
		if r.EndpointName != "" && r.ClusterName != "" {
			return r.ClusterName + "/" + r.EndpointName
		}
		return dash(r.EndpointID) + " (deleted)"
	case api.UsageByModel:
		return dash(r.Model)
	case api.UsageByUser:
		return dash(firstNonEmpty(r.Username, r.UserID))
	case api.UsageByToken:
		user := firstNonEmpty(r.Username, r.UserID, "-")
		switch {
		case r.TokenID == "":
			return user + " portal"
		case r.TokenName != "":
			return user + " " + r.TokenName + " (" + r.TokenID + ")"
		default:
			return user + " " + r.TokenID + " (revoked)"
		}
	}
	return ""
}

func fmtInt(n int64) string { return strconv.FormatInt(n, 10) }

// getRaw copies a non-JSON answer (a CSV export) to w.
func (c *Client) getRaw(ctx context.Context, path, accept string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "hubctl/"+version.Version)
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return transportError(c.base, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return fmt.Errorf("the hub at %s answered with a redirect to %q: check --hub (it must be the hub's public URL)",
			c.base, resp.Header.Get("Location"))
	}
	if resp.StatusCode >= 400 {
		return decodeHubError(resp)
	}
	_, err = io.Copy(w, io.LimitReader(resp.Body, maxResponseBytes))
	return err
}
