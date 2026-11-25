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
