package usage

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDailyMonths(t *testing.T) {
	for now, want := range map[time.Time]string{
		time.Date(2026, 10, 1, 7, 0, 0, 0, time.UTC):  "2026-09,2026-10",
		time.Date(2026, 10, 2, 7, 0, 0, 0, time.UTC):  "2026-09,2026-10",
		time.Date(2026, 10, 3, 7, 0, 0, 0, time.UTC):  "2026-10",
		time.Date(2026, 1, 1, 7, 0, 0, 0, time.UTC):   "2025-12,2026-01",
		time.Date(2026, 3, 31, 23, 0, 0, 0, time.UTC): "2026-03",
	} {
		got := DailyMonths(now)
		if s := join(got); s != want {
			t.Errorf("%s: %s, want %s", now, s, want)
		}
	}
}

func join(ss []string) string {
	out := ""
	for i, s := range ss {
		if i > 0 {
			out += ","
		}
		out += s
	}
	return out
}

func TestDailyRun(t *testing.T) {
	us := fixtureUsers()
	for i := range us {
		us[i].Role = "bedrock-user-usage-" + string(rune('a'+i))
	}
	us = append(us, User{Email: "nobody@example.test"}) // no role: no file
	files := map[string]UserFile{}
	fleets := map[string]FleetUsage{}
	run := DailyRun{Account: acct, ID: "usage", Users: us,
		Source: exportDir(t, map[string]string{"2026-10": "cur-this-month.parquet"}),
		PutUsage: func(_ context.Context, key string, v any) error {
			files[key] = v.(UserFile)
			return nil
		},
		PutFleet: func(_ context.Context, month string, v FleetUsage) error {
			fleets[month] = v
			return nil
		},
		Now: time.Date(2026, 10, 2, 7, 0, 0, 0, time.UTC)}
	var logged []string
	if err := run.Run(context.Background(), func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }); err != nil {
		t.Fatal(err)
	}
	if len(files) != 8 || len(fleets) != 2 {
		t.Fatalf("%d files, %d fleet usages", len(files), len(fleets))
	}
	// The rows read and kept are logged, to see a run's memory grow in CloudWatch.
	if !slices.ContainsFunc(logged, func(l string) bool {
		return strings.HasPrefix(l, "2026-10: 1 export files, ") && strings.Contains(l, " rows scanned, ") && strings.Contains(l, " lines kept, ")
	}) {
		t.Errorf("%q", logged)
	}
	a := files["bedrock-admin/usage/usage/bedrock-user-usage-a/2026-10.json"]
	if a.TotalUSD == 0 || len(a.Days) == 0 || a.Month != "2026-10" {
		t.Errorf("a: %+v", a)
	}
	if sep := files["bedrock-admin/usage/usage/bedrock-user-usage-a/2026-09.json"]; sep.TotalUSD != 0 || sep.Month != "2026-09" {
		t.Errorf("september (no export): %+v", sep)
	}
	if f := fleets["2026-10"]; f.Account != acct || f.ID != "usage" || len(f.Days) != 2 || f.People != nil {
		t.Errorf("fleet: %+v", f)
	}
	// The file says when the run wrote it and when AWS last wrote the export it read, so a quiet
	// setup's old last charge isn't mistaken for a stopped run.
	if f := fleets["2026-10"]; f.UpdatedAt != "2026-10-02T07:00:00Z" || f.ExportAt == "" {
		t.Errorf("fleet times: updated %q, export %q", f.UpdatedAt, f.ExportAt)
	}
	if f := fleets["2026-09"]; f.ExportAt != "" {
		t.Errorf("september has no export, but export_at %q", f.ExportAt)
	}

	// With include_emails, the fleet usage has each user's spend by role, as their own file.
	run.FleetPeople = true
	if err := run.Run(context.Background(), t.Logf); err != nil {
		t.Fatal(err)
	}
	ps := fleets["2026-10"].People
	if len(ps) != 4 || ps[0].Role != "bedrock-user-usage-a" || ps[0].TrackedUSD != a.TotalUSD || len(ps[0].Days) != len(a.Days) || len(ps[0].Models) != len(a.Models) {
		t.Errorf("people: %+v", ps)
	}
}

func TestVmHWM(t *testing.T) {
	status := "Name:\tbootstrap\nVmPeak:\t 1300000 kB\nVmHWM:\t   23552 kB\nVmRSS:\t   20000 kB\n"
	if got := vmHWM(status); got != 23552<<10 {
		t.Fatal(got)
	}
	if got := vmHWM("Name:\tx\n"); got != 0 {
		t.Fatal(got)
	}
}
