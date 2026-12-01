package fleet

import (
	"reflect"
	"testing"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

func TestForecast(t *testing.T) {
	at := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	days := []DayUsage{{TrackedUSD: 10}, {TrackedUSD: 20}, {TrackedUSD: 5, Partial: true}}
	// 30 over 2 complete days: 15 a day for the 28 days left of April, after the 30 so far.
	if f := Forecast("2026-04", days, at); f == nil || *f != 450 {
		t.Fatalf("current: %v", f)
	}
	if f := Forecast("2026-03", days, at); f == nil || *f != 35 {
		t.Fatalf("past month is its total: %v", f)
	}
	if f := Forecast("2026-04", []DayUsage{{TrackedUSD: 3, Partial: true}}, at); f != nil {
		t.Fatalf("no complete day: %v", *f)
	}
	if f := Forecast("2026-05", nil, at); f != nil {
		t.Fatalf("future: %v", *f)
	}
	// Never below what was spent.
	if f := Forecast("2026-04", []DayUsage{{TrackedUSD: 0}, {TrackedUSD: 900, Partial: true}}, at); f == nil || *f != 900 {
		t.Fatalf("below spent: %v", f)
	}
}

func TestPersonForecast(t *testing.T) {
	r := Report{Month: "2026-04", ReportedAt: time.Date(2026, 4, 16, 0, 0, 0, 0, time.UTC)}
	if f := PersonForecast(Person{SpendUSD: 10}, r); f == nil || *f != 20 {
		t.Fatalf("%v", f)
	}
	r.ReportedAt = time.Date(2026, 4, 1, 6, 0, 0, 0, time.UTC)
	if f := PersonForecast(Person{SpendUSD: 10}, r); f != nil {
		t.Fatalf("first day: %v", *f)
	}
}

// regionUsage is a setup with two products; web calls from two regions and two models.
func regionUsage(month string, scale float64) *usage.FleetUsage {
	web := usage.FleetProduct{Product: "web", ActiveUsers: 2, Onboarded: 3, TrackedUSD: 30 * scale,
		Regions: []usage.FleetSlice{{Key: "us-west-2", ActiveUsers: 2, TrackedUSD: 20 * scale}, {Key: "eu-central-1", ActiveUsers: 1, TrackedUSD: 10 * scale}},
		Models:  []usage.FleetSlice{{Key: "sonnet", ActiveUsers: 2, TrackedUSD: 25 * scale}, {Key: "haiku", ActiveUsers: 1, TrackedUSD: 5 * scale}}}
	// An old file: no splits.
	old := usage.FleetProduct{Product: "data", ActiveUsers: 1, Onboarded: 1, TrackedUSD: 4 * scale}
	day := func(d string, f float64) usage.FleetDay {
		w := web
		w.TrackedUSD, w.Regions, w.Models = web.TrackedUSD*f, scaled(web.Regions, f), scaled(web.Models, f)
		o := old
		o.TrackedUSD *= f
		return usage.FleetDay{Date: d, ActiveUsers: 3, TrackedUSD: w.TrackedUSD + o.TrackedUSD, Products: []usage.FleetProduct{w, o}}
	}
	return &usage.FleetUsage{Schema: 1, Account: "111122223333", ID: "p", Month: month, AsOf: month + "-02T20:00:00Z",
		Products: []usage.FleetProduct{web, old}, Days: []usage.FleetDay{day(month+"-01", 0.5), day(month+"-02", 0.5)}}
}

func scaled(s []usage.FleetSlice, f float64) []usage.FleetSlice {
	out := []usage.FleetSlice{}
	for _, x := range s {
		x.TrackedUSD *= f
		out = append(out, x)
	}
	return out
}

func TestUsageByRegionAndModel(t *testing.T) {
	us := map[string]*usage.FleetUsage{"a": regionUsage("2026-05", 1)}
	want := []SliceUsage{{"us-west-2", 1, 2, 20}, {"eu-central-1", 1, 1, 10}, {usage.UnknownRegion, 1, 1, 4}}
	if got := UsageByRegion(us, ""); !reflect.DeepEqual(got, want) {
		t.Errorf("regions %+v", got)
	}
	if got := UsageByRegion(us, "data"); !reflect.DeepEqual(got, []SliceUsage{{usage.UnknownRegion, 1, 1, 4}}) {
		t.Errorf("data regions %+v", got)
	}
	if got := UsageByModel(us, "web"); !reflect.DeepEqual(got, []SliceUsage{{"sonnet", 1, 2, 25}, {"haiku", 1, 1, 5}}) {
		t.Errorf("models %+v", got)
	}
	// --call-region keeps that region's part of each product.
	eu := Pick{CallRegion: "eu-central-1"}
	if p := UsageByProduct(us, eu); len(p) != 1 || p[0] != (ProductUsage{Product: "web", Setups: 1, ActiveUsers: 1, Onboarded: 3, TrackedUSD: 10}) {
		t.Errorf("products in eu %+v", p)
	}
	now := time.Date(2026, 5, 3, 0, 0, 0, 0, time.UTC)
	if d := UsageByDay(us, "2026-05", eu, now); d[0].TrackedUSD != 5 || d[1].TrackedUSD != 5 || d[2].TrackedUSD != 0 {
		t.Errorf("days in eu %+v", d)
	}
	if got := Tracked(us["a"], Pick{CallRegion: usage.UnknownRegion}); got != 4 {
		t.Errorf("tracked unknown %v", got)
	}
}

func TestSummarizeFleet(t *testing.T) {
	now := time.Date(2026, 5, 3, 12, 0, 0, 0, time.UTC)
	reports := []Report{
		{Account: "111122223333", ID: "p", Status: StatusActive, ReportedAt: now.Add(-time.Hour), Users: Counts{Onboarded: 4, Paused: 1, NearLimit: 2}},
		{Account: "111122223333", ID: "q", Status: StatusActive, ReportedAt: now.Add(-48 * time.Hour), Users: Counts{Onboarded: 2}},
		{Account: "444455556666", ID: "r", Status: StatusUninstalled, ReportedAt: now, Users: Counts{Onboarded: 9}},
	}
	cur := map[string]*usage.FleetUsage{Key("111122223333", "p"): regionUsage("2026-05", 1)}
	prev := map[string]*usage.FleetUsage{Key("111122223333", "p"): regionUsage("2026-04", 2)}
	s := SummarizeFleet(reports, cur, prev, "2026-05", "2026-04", Pick{}, now)
	if s.SpendUSD != 34 || s.Setups != 2 || s.Stale != 1 || s.NoUsage != 1 || s.Accounts != 1 || s.Regions != 2 ||
		s.Onboarded != 6 || s.Paused != 1 || s.NearLimit != 2 || s.ActiveUsers != 3 || *s.CompareActiveUsers != 3 {
		t.Fatalf("%+v", s)
	}
	// April through the 3rd: both of its days, 68; the whole month the same.
	if *s.CompareToDateUSD != 68 || *s.CompareUSD != 68 || *s.ChangePercent != -50 {
		t.Fatalf("compare %+v", s)
	}
	// Day 1 and 2 complete (17 each), so 17 a day for the 29 days left.
	if s.ForecastUSD == nil || *s.ForecastUSD != 34+17*29 {
		t.Fatalf("forecast %v", s.ForecastUSD)
	}
	st := StatsOf(reports[0], cur[Key("111122223333", "p")], prev[Key("111122223333", "p")], "2026-05", "2026-04", Pick{Product: "web"}, now)
	if st.TrackedUSD != 30 || *st.CompareUSD != 60 || *st.ChangePercent != -50 || st.Stale || !st.HasUsage {
		t.Fatalf("stats %+v", st)
	}
	if !StatsOf(reports[1], nil, nil, "2026-05", "", Pick{}, now).Stale {
		t.Fatal("q is stale")
	}
	// A setup without a usage file for the compare month compares with nothing spent.
	if st := StatsOf(reports[0], cur[Key("111122223333", "p")], nil, "2026-05", "2026-04", Pick{}, now); st.CompareUSD == nil || *st.CompareUSD != 0 {
		t.Fatalf("no compare file: %+v", st)
	}
	// p's export stopped on Apr 29, days behind its report: no forecast from the days it missed.
	stopped := *cur[Key("111122223333", "p")]
	stopped.AsOf = "2026-04-29T18:00:00Z"
	if st := StatsOf(reports[0], &stopped, nil, "2026-05", "", Pick{}, now); st.ForecastUSD != nil || st.StoppedAt != stopped.AsOf {
		t.Fatalf("stopped export: %+v", st)
	}
}

func TestRankModels(t *testing.T) {
	may := regionUsage("2026-05", 1)
	apr := regionUsage("2026-04", 1)
	apr.Products[0].Models = []usage.FleetSlice{{Key: "haiku", ActiveUsers: 2, TrackedUSD: 25}, {Key: "sonnet", ActiveUsers: 1, TrackedUSD: 5}}
	byMonth := map[string]map[string]*usage.FleetUsage{"2026-04": {"a": apr}, "2026-05": {"a": may}}
	r := RankModels(byMonth, []string{"2026-04", "2026-05"}, "")
	if len(r.Models) != 3 || r.Models[0].Model != "sonnet" || r.Models[1].Model != "haiku" || r.Models[2].Model != UnknownModel {
		t.Fatalf("%+v", r.Models)
	}
	sonnet := r.Models[0]
	if sonnet.Periods[0].Rank != 2 || sonnet.Periods[1].Rank != 1 || *sonnet.Change != 1 || sonnet.Periods[1].SharePercent != 73.5 {
		t.Fatalf("sonnet %+v", sonnet)
	}
	if *r.Models[1].Change != -1 || *r.Models[2].Change != 0 {
		t.Fatalf("changes %+v", r.Models)
	}
	d := RankModelsByDay(map[string]*usage.FleetUsage{"a": may}, "2026-05", "web", time.Date(2026, 5, 3, 0, 0, 0, 0, time.UTC))
	if len(d.Periods) != 3 || len(d.Models) != 2 || d.Models[0].Periods[0].Rank != 1 || d.Models[0].Periods[2].Rank != 0 {
		t.Fatalf("by day %+v", d)
	}
}

func TestDetail(t *testing.T) {
	now := time.Date(2026, 5, 3, 12, 0, 0, 0, time.UTC)
	r := Report{Account: "111122223333", ID: "p", Status: StatusActive, Month: "2026-05", ReportedAt: now,
		Users:  Counts{Onboarded: 1},
		People: []Person{{Email: "achen@example.com", Product: "web", SpendUSD: 10}}}
	d := Detail(r, regionUsage("2026-05", 1), regionUsage("2026-04", 2), "2026-05", "2026-04", now)
	if len(d.Days) != 3 || len(d.CompareDays) != 30 || len(d.Products) != 2 || d.Regions[0].Key != "us-west-2" || d.Models[0].Key != "sonnet" {
		t.Fatalf("usage: %+v", d)
	}
	if d.Stats.TrackedUSD != 34 || d.Stats.CompareUSD == nil || *d.Stats.CompareUSD != 68 {
		t.Fatalf("stats: %+v", d.Stats)
	}
	if len(d.Users) != 1 || d.Users[0].ForecastUSD == nil || d.NotListed != "" {
		t.Fatalf("users: %+v %q", d.Users, d.NotListed)
	}
	r.People = nil
	d = Detail(r, nil, nil, "2026-05", "", now)
	if len(d.Days) != 0 || d.CompareDays != nil || d.NotListed == "" || d.Users == nil {
		t.Fatalf("no usage: %+v", d)
	}
}

func TestCompareGroup(t *testing.T) {
	g := Group{Name: "a", Members: []string{"111122223333"}}
	reports := []Report{{Account: "111122223333", ID: "p", Status: StatusActive}}
	key := Key("111122223333", "p")
	row := GroupSummary{}
	CompareGroup(&row, g, reports, map[string]*usage.FleetUsage{key: regionUsage("2026-05", 1)},
		map[string]*usage.FleetUsage{key: regionUsage("2026-04", 2)}, "2026-05", "2026-04", time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC))
	// Through May 1: half of April's 68.
	if *row.CompareUSD != 34 || *row.ChangePercent != 0 {
		t.Fatalf("to date: %+v", row)
	}
	CompareGroup(&row, g, reports, map[string]*usage.FleetUsage{key: regionUsage("2026-05", 1)},
		map[string]*usage.FleetUsage{key: regionUsage("2026-04", 2)}, "2026-05", "2026-04", time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC))
	if row.Compare != "2026-04" || *row.TrackedUSD != 34 || *row.CompareUSD != 68 || *row.ChangePercent != -50 {
		t.Fatalf("%+v", row)
	}
}

func TestThrough(t *testing.T) {
	us := map[string]*usage.FleetUsage{"k": regionUsage("2026-04", 2), "nil": nil}
	cut := Through(us, 1)
	u := cut["k"]
	if len(cut) != 1 || len(u.Days) != 1 || len(us["k"].Days) != 2 {
		t.Fatalf("days: %+v", cut)
	}
	web := u.Products[0]
	if web.TrackedUSD != 30 || web.ActiveUsers != 2 || web.Regions[0] != (usage.FleetSlice{Key: "us-west-2", ActiveUsers: 2, TrackedUSD: 20}) ||
		web.Models[1].TrackedUSD != 5 || u.Products[1].TrackedUSD != 4 || u.Products[1].Regions != nil {
		t.Fatalf("products: %+v", u.Products)
	}
	if got := Through(us, 0)["k"].Products[0]; got.TrackedUSD != 0 || got.Regions != nil {
		t.Fatalf("day 0: %+v", got)
	}
}

// The headline spend and onboarded users are fleet report's: each setup's month total, even when
// the rounded days add up a few cents apart, and the users of setups since moved.
func TestSummarizeFleetMatchesReport(t *testing.T) {
	now := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	reports := []Report{{Account: "111122223333", ID: "p", Status: StatusActive, ReportedAt: now, Users: Counts{Onboarded: 4}}}
	day := func(d string, usd float64) usage.FleetDay {
		return usage.FleetDay{Date: d, TrackedUSD: usd, ActiveUsers: 1}
	}
	cur := map[string]*usage.FleetUsage{
		Key("111122223333", "p"): {Month: "2026-05", Days: []usage.FleetDay{day("2026-05-01", 0.33), day("2026-05-02", 0.33)},
			Products: []usage.FleetProduct{{Product: "web", Onboarded: 4, ActiveUsers: 1, TrackedUSD: 0.67}}},
		Key("444455556666", "moved"): {Month: "2026-05", Days: []usage.FleetDay{day("2026-05-01", 1)},
			Products: []usage.FleetProduct{{Product: "web", Onboarded: 3, ActiveUsers: 2, TrackedUSD: 1}}},
	}
	s := SummarizeFleet(reports, cur, nil, "2026-05", "", Pick{}, now)
	if s.SpendUSD != 1.67 || s.ActiveUsers != 3 || s.ActiveOf != 7 || s.Onboarded != 4 {
		t.Fatalf("%+v", s)
	}
}
