package fleet

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

func fleetUsage(account, id, asOf string, products []usage.FleetProduct, days ...usage.FleetDay) *usage.FleetUsage {
	return &usage.FleetUsage{Schema: 1, Account: account, ID: id, Month: "2026-05", AsOf: asOf, Products: products, Days: days}
}

func TestReadUsage(t *testing.T) {
	s := store{}
	b, _ := json.Marshal(fleetUsage("1", "a", "2026-05-13T22:00:00Z", nil))
	s[UsageKey("1", "a", "2026-05")] = b
	s[UsageKey("2", "b", "2026-05")] = []byte("nope")
	reports := []Report{{Account: "1", ID: "a"}, {Account: "1", ID: "old"}}
	got, err := ReadUsage(context.Background(), s, "central", "2026-05", reports)
	if err != nil || len(got) != 1 || got["1/a.json"].ID != "a" {
		t.Fatalf("%v %v", got, err)
	}
	if _, err := ReadUsage(context.Background(), s, "central", "2026-05", []Report{{Account: "2", ID: "b"}}); err == nil {
		t.Fatal("want a bad file to fail")
	}
}

func TestOwnUsage(t *testing.T) {
	s := store{}
	b, _ := json.Marshal(fleetUsage("1", "late", "2026-05-31T22:00:00Z", nil))
	s[UsageKey("1", "late", "2026-05")] = b
	cur := fleetUsage("1", "now", "2026-06-01T08:00:00Z", nil)
	reports := []Report{{Account: "1", ID: "late", Month: "2026-05"}, {Account: "1", ID: "now", Month: "2026-06"}, {Account: "1", ID: "none", Month: "2026-06"}}
	got, err := OwnUsage(context.Background(), s, "central", "2026-06", reports, map[string]*usage.FleetUsage{"1/now.json": cur})
	if err != nil || len(got) != 2 || got["1/late.json"].Month != "2026-05" || got["1/now.json"] != cur {
		t.Fatalf("a setup that hasn't reported this month yet uses its last month's file: %v %v", got, err)
	}
}

func TestUsageAggregates(t *testing.T) {
	us := map[string]*usage.FleetUsage{
		"1/a.json": fleetUsage("1", "a", "2026-05-13T22:00:00Z",
			[]usage.FleetProduct{{Product: "rancher", ActiveUsers: 2, Onboarded: 3, TrackedUSD: 10}, {Product: "suma", ActiveUsers: 1, Onboarded: 1, TrackedUSD: 1}},
			usage.FleetDay{Date: "2026-05-01", ActiveUsers: 2, TrackedUSD: 4, Products: []usage.FleetProduct{{Product: "rancher", ActiveUsers: 1, TrackedUSD: 3}, {Product: "suma", ActiveUsers: 1, TrackedUSD: 1}}},
			usage.FleetDay{Date: "2026-05-13", ActiveUsers: 1, TrackedUSD: 7, Products: []usage.FleetProduct{{Product: "rancher", ActiveUsers: 1, TrackedUSD: 7}}}),
		"2/b.json": fleetUsage("2", "b", "2026-05-12T20:00:00Z",
			[]usage.FleetProduct{{Product: "rancher", ActiveUsers: 1, Onboarded: 4, TrackedUSD: 5}},
			usage.FleetDay{Date: "2026-05-01", ActiveUsers: 1, TrackedUSD: 5, Products: []usage.FleetProduct{{Product: "rancher", ActiveUsers: 1, TrackedUSD: 5}}}),
	}
	p := UsageByProduct(us, Pick{})
	if len(p) != 2 || p[0] != (ProductUsage{"rancher", 2, 3, 7, 15}) || p[1].Product != "suma" {
		t.Fatalf("%+v", p)
	}
	if p = UsageByProduct(us, Pick{Product: "suma"}); len(p) != 1 || p[0].Setups != 1 {
		t.Fatalf("%+v", p)
	}
	now := time.Date(2026, 5, 14, 9, 0, 0, 0, time.UTC)
	d := UsageByDay(us, "2026-05", Pick{}, now)
	if len(d) != 14 || d[0] != (DayUsage{"2026-05-01", 3, 9, false}) || d[11].Partial || !d[12].Partial || d[12].Date != "2026-05-13" {
		t.Fatalf("partial from the newest charge's day: %+v", d)
	}
	if d = UsageByDay(us, "2026-05", Pick{Product: "rancher"}, now); d[0].TrackedUSD != 8 || d[0].ActiveUsers != 2 || d[12].TrackedUSD != 7 {
		t.Fatalf("%+v", d)
	}
	if got := UsageProducts(us); len(got) != 2 || got[0] != "rancher" {
		t.Fatal(got)
	}
	if UsageAsOf(us) != "2026-05-13T22:00:00Z" {
		t.Fatal(UsageAsOf(us))
	}
}

func TestUsageByMonth(t *testing.T) {
	if got := LastMonths("2026-02", 3); strings.Join(got, ",") != "2025-12,2026-01,2026-02" {
		t.Fatal(got)
	}
	byMonth := map[string]map[string]*usage.FleetUsage{
		"2026-04": {"1/a.json": fleetUsage("1", "a", "", []usage.FleetProduct{{Product: "rancher", ActiveUsers: 1, Onboarded: 2, TrackedUSD: 3.5}})},
		"2026-05": {
			"1/a.json": fleetUsage("1", "a", "", []usage.FleetProduct{{Product: "rancher", ActiveUsers: 2, Onboarded: 3, TrackedUSD: 10}, {Product: "suma", ActiveUsers: 1, Onboarded: 1, TrackedUSD: 1}}),
			"2/b.json": fleetUsage("2", "b", "", []usage.FleetProduct{{Product: "suma", ActiveUsers: 1, Onboarded: 4, TrackedUSD: 5}}),
		},
	}
	now := time.Date(2026, 5, 14, 9, 0, 0, 0, time.UTC)
	m := UsageByMonth(byMonth, LastMonths("2026-05", 3), Pick{}, now)
	if len(m) != 3 || m[0] != (MonthUsage{Month: "2026-03"}) || m[1] != (MonthUsage{"2026-04", 1, 1, 2, 3.5, false}) ||
		m[2] != (MonthUsage{"2026-05", 2, 4, 8, 16, true}) {
		t.Fatalf("%+v", m)
	}
	if m = UsageByMonth(byMonth, []string{"2026-04", "2026-05"}, Pick{Product: "suma"}, now); m[0] != (MonthUsage{Month: "2026-04"}) ||
		m[1] != (MonthUsage{"2026-05", 2, 2, 5, 6, true}) {
		t.Fatalf("product: %+v", m)
	}
}

func TestUseTrackedSpend(t *testing.T) {
	// The same person in two setups of one account: both budgets saw $3.65, the roles $3 and $0.65.
	at := time.Date(2026, 5, 20, 7, 0, 0, 0, time.UTC)
	asOf := "2026-05-19T05:00:00Z"
	reports := []Report{
		{Account: "1", ID: "old", Product: "sec", Month: "2026-05", SpendUSD: 3.65, ReportedAt: at,
			Products: []ProductSummary{{Product: "sec", SpendUSD: 3.65}, {Product: "qa", SpendUSD: 1}}},
		{Account: "1", ID: "new", Product: "sec", Month: "2026-05", SpendUSD: 3.65, ReportedAt: at, Products: []ProductSummary{{Product: "sec", SpendUSD: 3.65}}},
		{Account: "2", ID: "nousage", Month: "2026-05", SpendUSD: 7},
		{Account: "3", ID: "lastmonth", Month: "2026-04", SpendUSD: 9, ReportedAt: at},
		{Account: "4", ID: "stale", Month: "2026-05", SpendUSD: 900, ReportedAt: at},
	}
	us := map[string]*usage.FleetUsage{
		"1/old.json":       {Month: "2026-05", AsOf: asOf, Products: []usage.FleetProduct{{Product: usage.NoProduct, TrackedUSD: 2}, {Product: "sec", TrackedUSD: 1}}},
		"1/new.json":       {Month: "2026-05", AsOf: asOf, Products: []usage.FleetProduct{{Product: "sec", TrackedUSD: 0.4}, {Product: "moved", TrackedUSD: 0.25}}},
		"3/lastmonth.json": {Month: "2026-05", AsOf: asOf, Products: []usage.FleetProduct{{Product: "x", TrackedUSD: 1}}},
		// The cost export stopped on May 3: the file has only the first days.
		"4/stale.json": {Month: "2026-05", AsOf: "2026-05-03T18:00:00Z", Products: []usage.FleetProduct{{Product: "x", TrackedUSD: 24}}},
	}
	UseTrackedSpend(reports, us)
	old, new := reports[0], reports[1]
	if old.SpendUSD != 3 || old.SpendFrom != SpendFromUsage || old.Products[0] != (ProductSummary{Product: "sec", SpendUSD: 3}) ||
		old.Products[1].SpendUSD != 0 {
		t.Errorf("old: %+v", old)
	}
	if new.SpendUSD != 0.65 || len(new.Products) != 2 || new.Products[0].SpendUSD != 0.4 || new.Products[1] != (ProductSummary{Product: "moved", SpendUSD: 0.25}) {
		t.Errorf("new: %+v", new)
	}
	if reports[2].SpendUSD != 7 || reports[2].SpendFrom != "" || reports[3].SpendUSD != 9 || reports[3].SpendFrom != "" ||
		reports[4].SpendUSD != 900 || reports[4].SpendFrom != "" {
		t.Errorf("without a current usage file of the report's month, budgets' spend stays: %+v", reports[2:])
	}
}

func TestUsageAsOfSkipsStoppedExports(t *testing.T) {
	us := map[string]*usage.FleetUsage{
		Key("1", "a"): fleetUsage("1", "a", "2026-05-20T10:00:00Z", nil),
		Key("1", "b"): fleetUsage("1", "b", "2026-05-20T04:00:00Z", nil),
		Key("2", "c"): fleetUsage("2", "c", "2026-05-03T18:00:00Z", nil), // stopped
		Key("2", "d"): fleetUsage("2", "d", "", nil),                     // not billed yet
	}
	if got := UsageAsOf(us); got != "2026-05-20T10:00:00Z" {
		t.Errorf("UsageAsOf = %q", got)
	}
	// An export one setup's run read hours ago holds the time back to it.
	us[Key("1", "b")].ExportAt = "2026-05-20T06:00:00Z"
	if got := UsageAsOf(us); got != "2026-05-20T06:00:00Z" {
		t.Errorf("UsageAsOf with an older export = %q", got)
	}
	us[Key("1", "b")].ExportAt = ""
	rs := []Report{{Account: "1", ID: "a", Status: StatusActive}, {Account: "1", ID: "b", Status: StatusActive},
		{Account: "2", ID: "c", Status: StatusActive}, {Account: "2", ID: "d", Status: StatusActive}}
	if got := StoppedExports(rs, us); len(got) != 1 || got[0].ID != "c" {
		t.Errorf("StoppedExports = %+v", got)
	}
	rs[2].Status = StatusMoved
	if got := StoppedExports(rs, us); len(got) != 0 {
		t.Errorf("a moved setup's export isn't stopped: %+v", got)
	}
	// Alone in view, a setup is checked against its own report, up to the end of the file's month.
	alone := map[string]*usage.FleetUsage{Key("2", "c"): us[Key("2", "c")]}
	r := Report{Account: "2", ID: "c", Status: StatusActive, ReportedAt: time.Date(2026, 5, 20, 7, 0, 0, 0, time.UTC)}
	if got := StoppedExports([]Report{r}, alone); len(got) != 1 {
		t.Errorf("a stopped export alone in view isn't found: %+v", got)
	}
	r.ReportedAt = time.Date(2026, 5, 4, 7, 0, 0, 0, time.UTC)
	if got := StoppedExports([]Report{r}, alone); len(got) != 0 {
		t.Errorf("an export a day behind its report is stopped: %+v", got)
	}
	r.ReportedAt = time.Date(2026, 7, 1, 7, 0, 0, 0, time.UTC)
	done := map[string]*usage.FleetUsage{Key("2", "c"): fleetUsage("2", "c", "2026-05-31T18:00:00Z", nil)}
	if got := StoppedExports([]Report{r}, done); len(got) != 0 {
		t.Errorf("a past month's file is stopped because the setup reported since: %+v", got)
	}
}

func TestStoppedUsageByDailyRun(t *testing.T) {
	now := time.Date(2026, 5, 20, 12, 0, 0, 0, time.UTC)
	fresh := now.Add(-5 * time.Hour).Format(time.RFC3339)
	at := func(u *usage.FleetUsage, updated, export string) *usage.FleetUsage {
		u.UpdatedAt, u.ExportAt = updated, export
		return u
	}
	us := map[string]*usage.FleetUsage{
		Key("1", "busy"): at(fleetUsage("1", "busy", "2026-05-20T06:00:00Z", nil), fresh, fresh),
		// Little use: its last charge is two weeks old, but its run refreshed the file today.
		Key("1", "quiet"): at(fleetUsage("1", "quiet", "2026-05-06T06:00:00Z", nil), fresh, fresh),
		// The run stopped on May 4; an apply since refreshed only the report.
		Key("2", "run"): at(fleetUsage("2", "run", "2026-05-03T18:00:00Z", nil), "2026-05-04T15:00:00Z", "2026-05-04T14:00:00Z"),
		// The run is fine, but the export it reads stopped on May 15.
		Key("3", "exp"): at(fleetUsage("3", "exp", "2026-05-15T06:00:00Z", nil), fresh, "2026-05-15T08:00:00Z"),
	}
	rs := []Report{
		{Account: "1", ID: "busy", Month: "2026-05", Status: StatusActive, Source: SourceLambda, ReportedAt: now},
		{Account: "1", ID: "quiet", Month: "2026-05", Status: StatusActive, Source: SourceLambda, ReportedAt: now},
		{Account: "2", ID: "run", Month: "2026-05", Status: StatusActive, Source: SourceApply, Version: "1.2.0", ReportedAt: now.Add(-20 * time.Hour)},
		{Account: "3", ID: "exp", Month: "2026-05", Status: StatusActive, Source: SourceLambda, ReportedAt: now},
	}
	got := StoppedUsage(rs, us, nil, "2026-05", now)
	if len(got) != 2 || got[0].ID != "run" || got[0].Cause != StoppedRun || got[0].Since != "2026-05-04T15:00:00Z" ||
		got[1].ID != "exp" || got[1].Cause != StoppedExport || got[1].Since != "2026-05-15T08:00:00Z" {
		t.Fatalf("want the stopped run and the stopped export, not the quiet setup: %+v", got)
	}
	if w := StoppedWhy(rs[2], got[0].Cause, got[0].Since); w != "the daily run hasn't reported since May 4 (its last report, on May 19, came from bedrock-admin apply 1.2.0); check the errors of its daily-run Lambda in that account (CloudWatch log group /aws/lambda/bedrock-monthly-unpause-run)" {
		t.Errorf("run: %q", w)
	}
	same := rs[2]
	same.ReportedAt = time.Date(2026, 5, 4, 21, 0, 0, 0, time.UTC)
	if w := StoppedWhy(same, got[0].Cause, got[0].Since); strings.Contains(w, "apply") {
		t.Errorf("an apply the same day as the last run is named: %q", w)
	}
	if w := StoppedWhy(rs[3], got[1].Cause, got[1].Since); w != "AWS hasn't written its cost export since May 15; check the export in that account (bedrock-admin doctor)" {
		t.Errorf("export: %q", w)
	}
	// The quiet setup's spend is tracked, and its old charge doesn't hold back the as-of time.
	UseTrackedSpend(rs, us)
	if rs[1].SpendFrom != SpendFromUsage || rs[2].SpendFrom == SpendFromUsage {
		t.Errorf("tracked spend: quiet %q, stopped %q", rs[1].SpendFrom, rs[2].SpendFrom)
	}
	if a := UsageAsOf(map[string]*usage.FleetUsage{Key("1", "busy"): us[Key("1", "busy")], Key("1", "quiet"): us[Key("1", "quiet")]}); a != "2026-05-20T06:00:00Z" {
		t.Errorf("UsageAsOf = %q", a)
	}
	// In June, before its first June file, the run that stopped in May shows from last month's file.
	june := now.AddDate(0, 0, 12)
	own := map[string]*usage.FleetUsage{Key("2", "run"): us[Key("2", "run")]}
	cur := map[string]*usage.FleetUsage{Key("1", "busy"): at(&usage.FleetUsage{Account: "1", ID: "busy", Month: "2026-06"}, june.Format(time.RFC3339), "")}
	if got := StoppedUsage(rs[:3:3], cur, own, "2026-06", june); len(got) != 1 || got[0].ID != "run" {
		t.Errorf("a run stopped last month isn't flagged this month: %+v", got)
	}
	// Viewing a past month, last month's own files don't count.
	if got := StoppedUsage(rs[:2:2], cur, own, "2026-04", june); len(got) != 0 {
		t.Errorf("past month: %+v", got)
	}
	// A modern daily run (UpdatedAt set) that found no cost export for the month at all is flagged
	// once more than UsageFreshness (48h) into the month, and its spend isn't treated as tracked.
	usMissing := map[string]*usage.FleetUsage{
		Key("1", "busy"):    us[Key("1", "busy")],
		Key("4", "missing"): at(&usage.FleetUsage{Account: "4", ID: "missing", Month: "2026-05"}, fresh, ""),
	}
	rsMissing := []Report{
		rs[0],
		{Account: "4", ID: "missing", Month: "2026-05", Status: StatusActive, Source: SourceLambda, ReportedAt: now},
	}
	if got := StoppedUsage(rsMissing, usMissing, nil, "2026-05", now); len(got) != 1 || got[0].ID != "missing" || got[0].Cause != StoppedExport || got[0].Since != "" {
		t.Fatalf("missing export mid-month: %+v", got)
	} else if w := StoppedWhy(rsMissing[1], got[0].Cause, got[0].Since); w != "AWS hasn't written a cost export for this month; check the export in that account (bedrock-admin doctor)" {
		t.Errorf("missing export why: %q", w)
	}
	UseTrackedSpend(rsMissing, usMissing)
	if rsMissing[1].SpendFrom == SpendFromUsage {
		t.Errorf("missing export should not replace report spend with $0 tracked spend")
	}
}
