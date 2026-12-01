package cli

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jxdn/gpucloud-api/api"
)

// newBillingCmd is hubctl billing (spec 13 §10.1): GPU and disk usage and
// cost, monthly statements and prices.
func (a *app) newBillingCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "billing",
		Short: "GPU and disk usage, cost, statements and prices",
		Long: "GPU pods cost per GPU-hour by model, from when the pod is scheduled until it\n" +
			"stops; their disks cost per GiB-month (730 hours) for as long as they exist,\n" +
			"stopped or not. Months and days are in the hub's billing time zone.\n" +
			"Users see their own; admins see everyone's.",
	}
	cmd.AddCommand(a.newBillingUsageCmd(), a.newBillingStatementCmd(), a.newBillingPricesCmd())
	return cmd
}

func (a *app) newBillingUsageCmd() *cobra.Command {
	var from, to, by, kind, user string
	cmd := &cobra.Command{
		Use:   "usage",
		Short: "Show GPU-hours, GiB-months and their cost",
		Long: "Show GPU-hours and GiB-months with their cost, grouped by --by.\n\n" +
			"--from and --to take a date (2026-11-01) or an RFC 3339 time. A date --to\n" +
			"includes that day. Without them: this month so far. -o csv exports one row per\n" +
			"pod, month, kind and unit price (--by is ignored).",
		Example: "  hubctl billing usage\n" +
			"  hubctl billing usage --from 2026-11-01 --to 2026-11-30 --by user,model\n" +
			"  hubctl billing usage --by day --kind gpu\n" +
			"  hubctl billing usage --from 2026-11-01 --to 2026-11-30 -o csv > billing.csv",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			ctx := ctxOf(cmd)
			q := api.BillingUsageQuery{Kind: api.PriceKind(kind)}
			for g := range strings.SplitSeq(by, ",") {
				if g = strings.TrimSpace(g); g != "" {
					q.By = append(q.By, api.BillingGroupBy(g))
				}
			}
			if user != "" {
				if q.UserID, err = resolveUsageUser(ctx, c, user); err != nil {
					return err
				}
			}
			v := q.Values()
			for _, f := range []struct {
				name, val string
				end       bool
			}{{"from", from, false}, {"to", to, true}} {
				s, err := billingTimeFlag("--"+f.name, f.val, f.end)
				if err != nil {
					return err
				}
				if s != "" {
					v.Set(f.name, s)
				}
			}
			if a.output == "csv" {
				return c.getRaw(ctx, "/api/v1/billing/usage/export.csv?"+v.Encode(), "text/csv", cmd.OutOrStdout())
			}
			var resp api.BillingUsageResponse
			if err := c.get(ctx, "/api/v1/billing/usage?"+v.Encode(), &resp); err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), resp)
			}
			return printBillingUsage(cmd.OutOrStdout(), resp)
		},
	}
	f := cmd.Flags()
	f.StringVar(&from, "from", "", "first day (2026-11-01) or RFC 3339 time; default: the start of this month")
	f.StringVar(&to, "to", "", "last day, included (2026-11-30), or an exclusive RFC 3339 time; default: now")
	f.StringVar(&by, "by", "month", "group by day or month, plus any of user, model, cluster, pod (month,user)")
	f.StringVar(&kind, "kind", "", "only gpu or disk")
	f.StringVar(&user, "user", "", "only this user: a username or ID (admins; others can name only themselves)")
	return cmd
}

// billingTimeFlag passes an RFC 3339 time through and checks a date; a date
// --to becomes the next day, as the API's to is exclusive. The hub reads
// dates in its billing time zone.
func billingTimeFlag(flag, s string, end bool) (string, error) {
	if s == "" {
		return "", nil
	}
	if _, err := time.Parse(time.RFC3339, s); err == nil {
		return s, nil
	}
	d, err := time.Parse(api.BillingDayFormat, s)
	if err != nil {
		return "", fmt.Errorf("%s %q: want a date (2026-11-29) or an RFC 3339 time (2026-11-29T00:00:00Z)", flag, s)
	}
	if end {
		d = d.AddDate(0, 0, 1)
	}
	return d.Format(api.BillingDayFormat), nil
}

func printBillingUsage(w io.Writer, r api.BillingUsageResponse) error {
	loc, err := time.LoadLocation(r.TimeZone)
	if err != nil {
		loc = time.UTC
	}
	printf(w, "Billing usage %s to %s (%s), %s\n", r.From.In(loc).Format(time.DateTime), r.To.In(loc).Format(time.DateTime), r.TimeZone, r.Currency)
	has := func(g api.BillingGroupBy) bool { return api.BillingUsageQuery{By: r.By}.Has(g) }
	var header []string
	if has(api.BillingByDay) || has(api.BillingByMonth) {
		header = append(header, "PERIOD")
	}
	if has(api.BillingByUser) {
		header = append(header, "USER", "BILLING CODE")
	}
	if has(api.BillingByModel) {
		header = append(header, "MODEL")
	}
	if has(api.BillingByCluster) {
		header = append(header, "CLUSTER")
	}
	if has(api.BillingByPod) {
		header = append(header, "POD")
	}
	t := newTable(w, append(header, "KIND", "QUANTITY", "COST", "NOTES")...)
	for _, row := range r.Rows {
		var cols []string
		if has(api.BillingByDay) || has(api.BillingByMonth) {
			cols = append(cols, row.Period)
		}
		if has(api.BillingByUser) {
			cols = append(cols, dash(firstNonEmpty(row.UserName, row.UserID)), dash(row.BillingCode))
		}
		if has(api.BillingByModel) {
			cols = append(cols, dash(string(row.Model)))
		}
		if has(api.BillingByCluster) {
			cols = append(cols, dash(firstNonEmpty(row.ClusterName, row.ClusterID)))
		}
		if has(api.BillingByPod) {
			cols = append(cols, dash(firstNonEmpty(row.PodName, row.PodID)))
		}
		unit := "GPU-h"
		if row.Kind == api.PriceKindDisk {
			unit = "GiB-month"
		}
		note := "-"
		if row.Unpriced {
			note = "partly unpriced"
		}
		t.row(append(cols, string(row.Kind), strconv.FormatFloat(row.Quantity, 'f', 3, 64)+" "+unit,
			api.FormatMicros(row.CostMicros), note)...)
	}
	total := make([]string, len(header)+3)
	total[0] = "TOTAL"
	t.row(append(total, api.FormatMicros(r.TotalCostMicros), "")...)
	return t.flush()
}

func (a *app) newBillingStatementCmd() *cobra.Command {
	var month string
	cmd := &cobra.Command{
		Use:   "statement",
		Short: "Show a month's totals per user, in cents",
		Long: "Show one month's GPU, disk and total cost per user with their billing code.\n" +
			"A month is final once it has ended in the hub's billing time zone.",
		Example: "  hubctl billing statement\n  hubctl billing statement --month 2026-11 -o json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			path := "/api/v1/billing/statements"
			if month != "" {
				if _, err := time.Parse(api.BillingMonthFormat, month); err != nil {
					return fmt.Errorf("--month %q: want YYYY-MM, e.g. 2026-11", month)
				}
				path += "?month=" + month
			}
			var st api.Statement
			if err := c.get(ctxOf(cmd), path, &st); err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), st)
			}
			w := cmd.OutOrStdout()
			state := "so far"
			if st.Final {
				state = "final"
			}
			printf(w, "Statement %s (%s, %s), %s\n", st.Month, state, st.TimeZone, st.Currency)
			t := newTable(w, "USER", "BILLING CODE", "GPU", "DISK", "TOTAL", "NOTES")
			for _, l := range st.Users {
				note := "-"
				if l.Unpriced {
					note = "partly unpriced"
				}
				t.row(dash(firstNonEmpty(l.UserName, l.UserID)), dash(l.BillingCode), api.FormatCents(l.GPUCents),
					api.FormatCents(l.DiskCents), api.FormatCents(l.TotalCents), note)
			}
			t.row("TOTAL", "", "", "", api.FormatCents(st.TotalCents), "")
			return t.flush()
		},
	}
	cmd.Flags().StringVar(&month, "month", "", "the month, YYYY-MM (default: this month)")
	return cmd
}

func (a *app) newBillingPricesCmd() *cobra.Command {
	var history bool
	cmd := &cobra.Command{
		Use:   "prices",
		Short: "Show GPU and disk prices",
		Long: "Show the prices in effect and those announced for later. GPUs are priced per\n" +
			"GPU-hour by model, disks per GiB-month. Admins can see every price ever set\n" +
			"with --history, and set prices with hubctl billing prices set.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := a.client()
			if err != nil {
				return err
			}
			var resp api.BillingPricesResponse
			if err := c.get(ctxOf(cmd), "/api/v1/billing/prices", &resp); err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), resp)
			}
			w := cmd.OutOrStdout()
			rows, status := resp.Current, "current"
			if history {
				if resp.History == nil {
					return fmt.Errorf("only admins can see the price history")
				}
				rows, status = resp.History, ""
			}
			t := newTable(w, "KIND", "MODEL", "PRICE", "PER", "EFFECTIVE FROM", "STATUS")
			add := func(p api.BillingPrice, s string) {
				per := "GPU-hour"
				if p.Kind == api.PriceKindDisk {
					per = "GiB-month"
				}
				t.row(string(p.Kind), dash(string(p.Model)), api.FormatMicros(p.PriceMicros)+" "+resp.Currency, per,
					p.EffectiveFrom.UTC().Format(time.RFC3339), s)
			}
			for _, p := range rows {
				add(p, dash(status))
			}
			if !history {
				for _, p := range resp.Upcoming {
					add(p, "upcoming")
				}
			}
			return t.flush()
		},
	}
	cmd.Flags().BoolVar(&history, "history", false, "every price ever set (admins)")
	cmd.AddCommand(a.newBillingPricesSetCmd())
	return cmd
}

func (a *app) newBillingPricesSetCmd() *cobra.Command {
	var from string
	cmd := &cobra.Command{
		Use:   "set gpu <model> <price> | set disk <price>",
		Short: "Set a GPU-hour or GiB-month price (admin)",
		Long: "Add a price, effective now or from --from (never in the past). Prices are\n" +
			"decimal amounts of the hub's currency with up to 6 decimals: a GPU price per\n" +
			"GPU-hour of that model, the disk price per GiB-month (730 hours). Older prices\n" +
			"stay in the history and keep applying to the time they covered.",
		Example: "  hubctl billing prices set gpu H100 2.50\n" +
			"  hubctl billing prices set disk 0.10 --from 2027-01-01T00:00:00+08:00",
		Args: cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			req := api.SetPriceRequest{Kind: api.PriceKind(args[0])}
			price := args[len(args)-1]
			switch {
			case req.Kind == api.PriceKindGPU && len(args) == 3:
				req.Model = api.GPUModel(strings.ToUpper(args[1]))
			case req.Kind == api.PriceKindDisk && len(args) == 2:
			default:
				return fmt.Errorf("usage: hubctl billing prices set gpu <model> <price> | set disk <price>")
			}
			var err error
			if req.PriceMicros, err = api.ParseMoneyMicros(price); err != nil {
				return fmt.Errorf("price: %w", err)
			}
			if from != "" {
				t, err := time.Parse(time.RFC3339, from)
				if err != nil {
					return fmt.Errorf("--from %q: want an RFC 3339 time, e.g. 2027-01-01T00:00:00+08:00", from)
				}
				req.EffectiveFrom = &t
			}
			c, _, err := a.client()
			if err != nil {
				return err
			}
			var p api.BillingPrice
			if err := c.post(ctxOf(cmd), "/api/v1/billing/prices", req, &p); err != nil {
				return err
			}
			if a.output == "json" {
				return printJSON(cmd.OutOrStdout(), p)
			}
			what := "disk price"
			if p.Kind == api.PriceKindGPU {
				what = string(p.Model) + " price"
			}
			printf(cmd.OutOrStdout(), "%s set to %s, effective %s\n", what, api.FormatMicros(p.PriceMicros), p.EffectiveFrom.UTC().Format(time.RFC3339))
			return nil
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "effective from this RFC 3339 time (default: now)")
	return cmd
}
