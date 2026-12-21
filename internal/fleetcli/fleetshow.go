package fleetcli

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
)

func (a *App) fleetShowCmd() *cobra.Command {
	var bucket, region, group, month, compare string
	cmd := &cobra.Command{
		Use:   "show <account>/<id>",
		Short: "Show one setup's configuration, usage and users",
		Long: `fleet show prints one setup's latest report and its month: the configuration it reported
(region, version, products, models, budget defaults), the spend so far with the forecast for the
end of the month and the comparison with --compare (the month before by default, through the same
day), then its spend by day (with the running total), product, region called from (as billed) and
model, and its users with their spend, limit and forecast.

It reads what fleet report reads: the central admin any setup, a group admin the setups of their
group (--group picks another saved group). --month shows an earlier month's usage; the
configuration and users are always the latest report's.`,
		Example: `  bedrock-fleet show 111122223333/team-a
  bedrock-fleet show 111122223333/team-a --month 2026-04 --compare 2026-03
  bedrock-fleet show 111122223333/team-a --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, now := cmd.Context(), a.Time().UTC()
			account, id, ok := strings.Cut(args[0], "/")
			if !ok || account == "" || id == "" {
				return fmt.Errorf("%q: want <account>/<id>, such as 111122223333/team-a", args[0])
			}
			// Checked like --by day: one month, which --month may pick.
			q := fleetQuery{By: "day", Month: month, Compare: compare, Months: 1}
			if err := checkFleetUsageFlags(q, now); err != nil {
				return err
			}
			if q.Month == "" {
				q.Month = now.Format("2006-01")
			}
			if q.Compare == "" {
				q.Compare = prevMonth(q.Month)
			}
			c, err := a.ProfileClients(ctx, region)
			if err != nil {
				return err
			}
			src, err := a.fleetSource(ctx, c, bucket, region, group)
			if err != nil {
				return err
			}
			reports, problems, err := fleet.ReadScope(ctx, src.S3, src.Bucket, src.Scope)
			if err != nil {
				return err
			}
			defer a.warnAll(problems)
			if src.Group != nil {
				reports = src.Group.Keep(reports)
			}
			if reports, err = fleet.Filter(reports, []string{account}, []string{id}); err != nil {
				return err
			}
			if len(reports) == 0 {
				return fmt.Errorf("%s: no such setup (account %s has none with id %s)", args[0], account, id)
			}
			r := reports[0]
			cur, err := fleet.ReadUsage(ctx, src.S3, src.Bucket, q.Month, reports)
			if err != nil {
				return err
			}
			prev, err := fleet.ReadUsage(ctx, src.S3, src.Bucket, q.Compare, reports)
			if err != nil {
				return err
			}
			k := fleet.Key(r.Account, r.ID)
			d := fleet.Detail(r, cur[k], prev[k], q.Month, q.Compare, now)
			if a.JSON {
				return a.writeJSON(d)
			}
			return writeFleetShow(a, d, accountNames(ctx, c)[r.Account], now)
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&bucket, "bucket", "", "name of the central report bucket (default: the one fleet init tagged in this account)")
	fl.StringVar(&region, "region", "", "region of the central report bucket (default: the bucket's own)")
	fl.StringVar(&group, "group", "", "read through this saved group (group admin) or as this group's readers would (central admin)")
	fl.StringVar(&month, "month", "", "the usage of this month (YYYY-MM) instead of the current one")
	fl.StringVar(&compare, "compare", "", "compare with this earlier month (YYYY-MM; default: the month before), through the same day for the current month")
	return cmd
}

// writeFleetShow prints a setup's detail; name is its account's name, if known.
func writeFleetShow(a *App, d fleet.SetupDetail, name string, now time.Time) error {
	r := d.Report
	title := r.Account + "/" + r.Display()
	if name != "" {
		title += " (" + name + ")"
	}
	status := r.Status
	if d.Stats.Stale {
		status = "stale"
	}
	models := "any allowed model"
	if len(r.Models) > 0 {
		models = strings.Join(r.Models, ", ")
	}
	limit := "-"
	if r.Defaults.LimitUSD > 0 {
		limit = fmt.Sprintf("$%.2f a month, paused at %d%%", r.Defaults.LimitUSD, r.Defaults.PauseAtPercent)
	}
	a.Printf("%s\n", title)
	summaryRows := [][]string{
		{"  Status", fmt.Sprintf("%s, reported %s (%s)", status, ago(now, r.ReportedAt), r.Source)},
		{"  Region", cmpOr(r.Region, "-")},
		{"  Version", cmpOr(r.Version, "-")},
		{"  Products", strings.Join(fleet.ProductNames(r), ", ")},
		{"  Models", models},
		{"  Web search", yesNo(r.WebSearch)},
		{"  Data retention", cmpOr(r.DataRetention, "unknown (bedrock-admin before data_retention)")},
		{"  Default limit", limit},
		{"  Users", r.Users.Text()},
		{"  Budget spend", fmt.Sprintf("$%.2f in %s", r.SpendUSD, cmpOr(r.Month, "-"))},
	}
	switch {
	case len(r.AppliedBy) > 0:
		for i, ap := range r.AppliedBy {
			lbl := "  "
			if i == 0 {
				lbl = "  Last applied by"
			}
			summaryRows = append(summaryRows, []string{lbl, formatApplier(ap, now)})
		}
	case r.IncludeEmails != nil && !*r.IncludeEmails:
		summaryRows = append(summaryRows, []string{"  Last applied by", "not recorded (include_emails: false)"})
	}
	writeTabs(a, nil, summaryRows)
	a.Printf("\n")
	if !d.Stats.HasUsage {
		a.Printf("No daily usage from this setup for %s.\n", d.Month)
	} else {
		spend := fmt.Sprintf("%s: $%.2f tracked", monthName(d.Month), d.Stats.TrackedUSD)
		if d.Stats.ForecastUSD != nil {
			spend += fmt.Sprintf(", forecast $%.2f by the end of the month", *d.Stats.ForecastUSD)
		}
		if why := fleet.StoppedWhy(d.Report, d.Stats.StoppedCause, d.Stats.StoppedAt); why != "" {
			spend += "; later spend is missing: " + why
		}
		if d.Compare != "" && d.Stats.CompareUSD != nil {
			through := fleet.CompareDay(d.Month, now)
			if through >= 31 {
				through = 0
			}
			label := monthName(d.Compare)
			if through > 0 {
				label += fmt.Sprintf(" (days 1-%d)", through)
			}
			spend += fmt.Sprintf("; %s: $%.2f (%s)", label, *d.Stats.CompareUSD, changeText(d.Stats.ChangePercent))
		}
		a.Printf("%s\n\n", spend)
		writeShowDays(a, d)
		a.Printf("\n")
		var rows [][]string
		for _, p := range d.Products {
			rows = append(rows, []string{p.Product, fmt.Sprint(p.ActiveUsers), usd(p.TrackedUSD)})
		}
		writeTabs(a, []string{"PRODUCT", "ACTIVE", "SPEND (USD)"}, rows)
		for _, s := range []struct {
			head string
			rows []fleet.SliceUsage
		}{{"CALLED FROM", d.Regions}, {"MODEL", d.Models}} {
			rows = nil
			for _, x := range s.rows {
				rows = append(rows, []string{x.Key, fmt.Sprint(x.ActiveUsers), usd(x.TrackedUSD)})
			}
			a.Printf("\n")
			writeTabs(a, []string{s.head, "ACTIVE", "SPEND (USD)"}, rows)
		}
	}
	a.Printf("\n")
	switch {
	case len(d.Users) > 0:
		var rows [][]string
		for _, u := range d.Users {
			regions, limit := "-", "-"
			if len(u.Regions) > 0 {
				regions = strings.Join(u.Regions, ",")
			}
			if u.LimitUSD > 0 {
				limit = usd(u.LimitUSD)
			}
			rows = append(rows, []string{u.Email, cmpOr(u.Product, fleet.NoProduct), u.Kind, yesNo(u.SetUp), yesNo(u.Paused), regions,
				usd(u.SpendUSD), limit, usdOr(u.ForecastUSD, "-")})
		}
		writeTabs(a, []string{"EMAIL", "PRODUCT", "KIND", "SET UP", "PAUSED", "CALLED FROM", "SPEND (USD)", "LIMIT (USD)", "FORECAST (USD)"}, rows)
		a.Printf("\n%s.\n", countUsers(len(rows)))
	case d.NotListed != "":
		a.Printf("Users not listed: %s.\n", d.NotListed)
	default:
		a.Printf("No users.\n")
	}
	a.Printf("SPEND by day, product, region and model is tracked spend from the daily usage; the users' SPEND is their budget's.\n")
	return nil
}

// writeShowDays prints the month's days with the running total, and the compare month's beside.
func writeShowDays(a *App, d fleet.SetupDetail) {
	header := []string{"DATE", "ACTIVE", "SPEND (USD)", "CUMULATIVE"}
	var was []float64
	if d.Compare != "" && len(d.CompareDays) > 0 {
		header = append(header, strings.ToUpper(shortMonth(d.Compare))+" CUMULATIVE")
		was = fleet.Cumulative(d.CompareDays)
	}
	cum := fleet.Cumulative(d.Days)
	var rows [][]string
	for i, day := range d.Days {
		date := day.Date
		if day.Partial {
			date += "*"
		}
		row := []string{date, fmt.Sprint(day.ActiveUsers), usd(day.TrackedUSD), usd(cum[i])}
		if was != nil {
			v := "-"
			if i < len(was) {
				v = usd(was[i])
			}
			row = append(row, v)
		}
		rows = append(rows, row)
	}
	writeTabs(a, header, rows)
	if slices.ContainsFunc(d.Days, func(d fleet.DayUsage) bool { return d.Partial }) {
		a.Printf("* still being billed; AWS adds spend up to a day late.\n")
	}
}

func formatApplier(ap fleet.Applier, now time.Time) string {
	var parts []string
	if p := shortARN(ap.ARN); p != "" {
		parts = append(parts, p)
	}
	if !ap.AppliedAt.IsZero() {
		parts = append(parts, ago(now, ap.AppliedAt))
	}
	if ap.Version != "" {
		parts = append(parts, ap.Version)
	}
	if len(parts) == 0 {
		return ap.Identity
	}
	return fmt.Sprintf("%s (%s)", ap.Identity, strings.Join(parts, ", "))
}

func shortARN(raw string) string {
	parts := strings.SplitN(strings.TrimSpace(raw), ":", 6)
	if len(parts) < 6 {
		return raw
	}
	res := parts[5]
	switch {
	case strings.HasPrefix(res, "role/"):
		name := res[strings.LastIndex(res, "/")+1:]
		if ps := (fleet.Caller{Kind: "role", Name: name}).PermissionSet(); ps != "" {
			return ps + " (SSO)"
		}
		return name
	case strings.HasPrefix(res, "user/"):
		return res[strings.LastIndex(res, "/")+1:] + " (user)"
	default:
		return res
	}
}
