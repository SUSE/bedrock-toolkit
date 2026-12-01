package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"

	"github.com/SUSE/bedrock-toolkit/internal/pause"
)

// The fixtures in tests/fixtures are shared with tests/e2e/suites/usage.robot. Regenerate them with
//
//	go test ./internal/usage -run TestFixtures -update
//
// and keep tests/fixtures/README.md (the expected numbers) in step.
var update = flag.Bool("update", false, "rewrite tests/fixtures")

const fixtures = "../../tests/fixtures"

type fixtureRow struct {
	Payer     string            `parquet:"bill_payer_account_id"`
	Principal string            `parquet:"line_item_iam_principal,optional"`
	Code      string            `parquet:"line_item_product_code"`
	UsageType string            `parquet:"line_item_usage_type"`
	Cost      float64           `parquet:"line_item_unblended_cost"`
	Start     time.Time         `parquet:"line_item_usage_start_date,timestamp(millisecond)"`
	Tags      map[string]string `parquet:"tags"`
	Product   map[string]string `parquet:"product"`
}

const acct = "111122223333"

func sts(role, session string) string {
	return "arn:aws:sts::" + acct + ":assumed-role/" + role + "/" + session
}

func iamUser(name string) string { return "arn:aws:iam::" + acct + ":user/" + name }

const (
	sonnet = "Claude Sonnet 4.5 (Amazon Bedrock Edition)"
	haiku  = "Claude Haiku 4.5 (Amazon Bedrock Edition)"
)

func row(principal, owner string, cost float64, day string, model string) fixtureRow {
	t, err := time.Parse("2006-01-02 15", day)
	if err != nil {
		panic(err)
	}
	r := fixtureRow{Payer: acct, Principal: principal, Code: "AmazonBedrock", UsageType: "USE1-MP:USE1_InputTokenCount-Units", Cost: cost, Start: t,
		Tags: map[string]string{}, Product: map[string]string{"product_name": model, "region": "us-east-1"}}
	if owner != "" {
		r.Tags[ownerTag] = owner
		r.Tags["user:product"] = "bedrock-e2e"
	}
	return r
}

// thisMonth: see tests/fixtures/README.md for the expected report.
func thisMonth() []fixtureRow {
	sso := "AWSReservedSSO_PowerUser_0123456789abcdef"
	return []fixtureRow{
		row(sts("bedrock-user-usage-a", "usage-a@example.test"), "usage-a@example.test", 10.00, "2026-10-01 09", sonnet),
		row(sts("bedrock-user-usage-a", "usage-a@example.test"), "usage-a@example.test", 2.50, "2026-10-02 10", haiku),
		row(sts("bedrock-user-usage-a", "usage-a@example.test"), "usage-a@example.test", 0.75, "2026-10-02 11", sonnet),
		row(sts("bedrock-user-usage-b", "usage-b@example.test"), "usage-b@example.test", 4.00, "2026-10-03 08", sonnet),
		row(sts("bedrock-user-usage-c", "usage-c@example.test"), "usage-c@example.test", 1.20, "2026-10-03 12", haiku),
		// Owner tag but no budget: untracked.
		row(sts("bedrock-user-usage-ghost", "usage-ghost@example.test"), "usage-ghost@example.test", 0.80, "2026-10-04 09", sonnet),
		// Personal role without the owner tag.
		row(sts("bedrock-user-usage-x", "usage-x@example.test"), "", 0.10, "2026-10-04 10", haiku),
		// SSO: also has spend in its personal role? No: a separate identity.
		row(sts(sso, "usage-sso@example.test"), "", 2.30, "2026-10-02 14", sonnet),
		row(sts(sso, "usage-sso@example.test"), "", 0.40, "2026-10-05 15", haiku),
		// usage-a calling through SSO, outside the personal role.
		row(sts(sso, "usage-a@example.test"), "", 0.60, "2026-10-05 16", sonnet),
		row(iamUser("usage-ci-bot"), "", 3.20, "2026-10-04 02", sonnet),
		row(sts("app-role", "session1"), "", 0.20, "2026-10-05 03", haiku),
		// Under a cent: left out of the list, counted in the total.
		row(iamUser("usage-tiny"), "", 0.004, "2026-10-05 04", haiku),
		// No caller: not a model call (for example S3 storage). Ignored.
		{Payer: acct, Code: "AmazonS3", UsageType: "TimedStorage-ByteHrs", Cost: 5.00, Start: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
			Tags: map[string]string{}, Product: map[string]string{"product_name": "Amazon Simple Storage Service"}},
	}
}

func lastMonth() []fixtureRow {
	sso := "AWSReservedSSO_PowerUser_0123456789abcdef"
	return []fixtureRow{
		row(sts("bedrock-user-usage-a", "usage-a@example.test"), "usage-a@example.test", 30.00, "2026-09-10 09", sonnet),
		row(sts("bedrock-user-usage-a", "usage-a@example.test"), "usage-a@example.test", 25.00, "2026-09-12 09", sonnet),
		row(sts("bedrock-user-usage-b", "usage-b@example.test"), "usage-b@example.test", 20.00, "2026-09-15 09", haiku),
		row(sts(sso, "usage-sso@example.test"), "", 1.00, "2026-09-20 09", sonnet),
	}
}

func lastSnapshot() pause.Snapshot {
	return pause.Snapshot{
		Month: "2026-09", TakenAt: time.Date(2026, 10, 1, 6, 0, 5, 0, time.UTC), Account: acct, ID: "usage",
		Users: []pause.SnapshotUser{
			{Email: "usage-a@example.test", Name: "a", Budget: "bedrock-usage-a", Role: "bedrock-user-usage-a", LimitUSD: 50, PauseAtPercent: 100, TriggerUSD: 50,
				State: pause.Paused, PausedAt: time.Date(2026, 9, 12, 14, 0, 0, 0, time.UTC)},
			{Email: "usage-b@example.test", Name: "b", Budget: "bedrock-usage-b", Role: "bedrock-user-usage-b", LimitUSD: 100, PauseAtPercent: 100, TriggerUSD: 100,
				State: pause.Armed},
			{Email: "usage-c@example.test", Name: "c", Budget: "bedrock-usage-c", Role: "bedrock-user-usage-c", LimitUSD: 30, PauseAtPercent: 100, TriggerUSD: 30,
				State: pause.PausedByHand, PausedAt: time.Date(2026, 9, 20, 9, 0, 0, 0, time.UTC), By: "admin@example.test", Reason: "key leak"},
		},
	}
}

func writeParquet(t *testing.T, path string, rows []fixtureRow) {
	t.Helper()
	var buf bytes.Buffer
	w := parquet.NewGenericWriter[fixtureRow](&buf)
	if _, err := w.Write(rows); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFixtures(t *testing.T) {
	if !*update {
		t.Skip("pass -update to rewrite tests/fixtures")
	}
	if err := os.MkdirAll(fixtures, 0o755); err != nil {
		t.Fatal(err)
	}
	writeParquet(t, filepath.Join(fixtures, "cur-this-month.parquet"), thisMonth())
	writeParquet(t, filepath.Join(fixtures, "cur-last-month.parquet"), lastMonth())
	b, _ := json.MarshalIndent(lastSnapshot(), "", "  ")
	if err := os.WriteFile(filepath.Join(fixtures, "snapshot-last-month.json"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// exportDir lays the fixtures out like the export: dir/data/BILLING_PERIOD=<month>/x.parquet.
func exportDir(t *testing.T, months map[string]string) DirSource {
	t.Helper()
	dir := t.TempDir()
	for month, file := range months {
		d := filepath.Join(dir, "data", "BILLING_PERIOD="+month)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(fixtures, file))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "part-0.parquet"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return DirSource{Dir: dir}
}

func readAll(t *testing.T, src Source, month string) []Line {
	t.Helper()
	var lines []Line
	n, err := ReadMonth(context.Background(), src, month, func(l Line) { lines = append(lines, l) })
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("files: %d", n)
	}
	return lines
}

func TestReadFixture(t *testing.T) {
	src := exportDir(t, map[string]string{"2026-10": "cur-this-month.parquet"})
	lines := readAll(t, src, "2026-10")
	if len(lines) != 13 {
		t.Fatalf("lines: %d (the S3 row has no caller and must be skipped)", len(lines))
	}
	l := lines[0]
	if l.Owner != "usage-a@example.test" || l.Cost != 10 || l.Model != sonnet ||
		!l.Start.Equal(time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)) || !strings.Contains(l.Principal, "bedrock-user-usage-a") {
		t.Fatalf("%+v", l)
	}
	if lines[6].Owner != "" {
		t.Fatalf("no owner tag: %+v", lines[6])
	}
	// No product_region_code column in the fixture: product['region'] instead.
	if l.Region != "us-east-1" {
		t.Fatalf("region %q", l.Region)
	}
}

// regionRow is a fixture row of an export with product_region_code.
type regionRow struct {
	fixtureRow
	RegionCode string `parquet:"product_region_code,optional"`
}

func TestReadRegionCode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data", "BILLING_PERIOD=2026-10")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	a := row(sts("bedrock-user-usage-a", "usage-a@example.test"), "usage-a@example.test", 1, "2026-10-01 09", sonnet)
	b := a
	b.Product = map[string]string{"product_name": sonnet}
	rows := []regionRow{{a, "eu-central-1"}, {a, ""}, {b, ""}}
	var buf bytes.Buffer
	w := parquet.NewGenericWriter[regionRow](&buf)
	if _, err := w.Write(rows); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "part-0.parquet"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	lines := readAll(t, DirSource{Dir: filepath.Dir(filepath.Dir(dir))}, "2026-10")
	got := []string{}
	for _, l := range lines {
		got = append(got, RegionOf(l))
	}
	if want := []string{"eu-central-1", "us-east-1", UnknownRegion}; !slices.Equal(got, want) {
		t.Fatalf("%v", got)
	}
}

func TestReadExportWritten(t *testing.T) {
	src := exportDir(t, map[string]string{"2026-10": "cur-this-month.parquet"})
	at := time.Date(2026, 10, 2, 4, 0, 0, 0, time.UTC)
	err := filepath.WalkDir(src.Dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			err = os.Chtimes(p, at, at)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := 0
	e, err := ReadExport(context.Background(), src, "2026-10", func(Line) { lines++ })
	if err != nil || e.Files != 1 || !e.Written.Equal(at) {
		t.Fatalf("%+v %v", e, err)
	}
	if e.Rows <= int64(lines) || lines == 0 { // the fixture has rows without a caller too
		t.Fatalf("scanned %d rows for %d lines", e.Rows, lines)
	}
}

func TestReadMissingMonth(t *testing.T) {
	src := exportDir(t, nil)
	n, err := ReadMonth(context.Background(), src, "2026-01", func(Line) {})
	if err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func fixtureUsers() []User {
	return []User{
		{Email: "usage-a@example.test", LimitUSD: 50, TriggerUSD: 50, PauseKnown: true, Pause: pause.Status{State: pause.Armed}},
		{Email: "usage-b@example.test", LimitUSD: 100, TriggerUSD: 100, PauseKnown: true, Pause: pause.Status{State: pause.Off}},
		{Email: "usage-c@example.test", LimitUSD: 30, TriggerUSD: 30, PauseKnown: true,
			Pause: pause.Status{State: pause.PausedByHand, PausedAt: time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC), Reason: "key leak"}},
		{Email: "usage-d@example.test", LimitUSD: 20, TriggerUSD: 20, PauseKnown: true, Pause: pause.Status{State: pause.Paused, PausedAt: time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC)}},
	}
}

func TestThisMonth(t *testing.T) {
	src := exportDir(t, map[string]string{"2026-10": "cur-this-month.parquet"})
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	r := Summarize("2026-10", "usage", readAll(t, src, "2026-10"), fixtureUsers(), now)
	if r.TrackedUSD != 18.45 || r.UntrackedUSD != 7.60 {
		t.Fatalf("totals: tracked %v untracked %v", r.TrackedUSD, r.UntrackedUSD)
	}
	a := r.Users[0]
	if a.SpentUSD != 13.25 || a.UsedPercent != 27 || a.ForecastUSD == nil || *a.ForecastUSD != 51 || a.PauseText != "armed" {
		t.Fatalf("a: %+v", a)
	}
	if b := r.Users[1]; b.ForecastUSD != nil || b.PauseText != "off until Nov 1" {
		t.Fatalf("b: %+v", b)
	}
	if c := r.Users[2]; c.PauseText != "PAUSED by hand (Oct 7: key leak)" || c.ForecastUSD == nil {
		t.Fatalf("c: %+v", c)
	}
	if d := r.Users[3]; d.SpentUSD != 0 || d.PauseText != "PAUSED (Oct 6)" || d.ForecastUSD != nil {
		t.Fatalf("d: %+v", d)
	}
	want := []Caller{
		{"usage-ci-bot", "IAM user", 3.20, "2026-10-04"},
		{"usage-sso@example.test", "SSO role PowerUser", 2.70, "2026-10-05"},
		{"usage-ghost@example.test", "personal role without budget: bedrock-user-usage-ghost", 0.80, "2026-10-04"},
		{"usage-a@example.test", "SSO role PowerUser", 0.60, "2026-10-05"},
		{"session1", "role app-role", 0.20, "2026-10-05"},
		{"usage-x@example.test", "personal role without owner tag: bedrock-user-usage-x", 0.10, "2026-10-04"},
	}
	if len(r.Untracked) != len(want) {
		t.Fatalf("callers: %+v", r.Untracked)
	}
	for i := range want {
		if r.Untracked[i] != want[i] {
			t.Errorf("caller %d: got %+v want %+v", i, r.Untracked[i], want[i])
		}
	}
	if !r.HasUntracked() {
		t.Fatal("HasUntracked")
	}
	var out bytes.Buffer
	r.Write(&out, Sections{Tracked: true, Untracked: true})
	for _, s := range []string{"2026-10 (to Oct 8, billing lags up to ~16 h)", "USERS", "FORECAST", "Tracked total", "$18.45",
		"UNTRACKED (outside personal roles)", "usage-ci-bot", "Untracked total", "$7.60"} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("missing %q in\n%s", s, out.String())
		}
	}
	if strings.Contains(out.String(), "usage-tiny") {
		t.Error("callers under $0.01 must be left out")
	}
	out.Reset()
	r.Write(&out, Sections{Untracked: true})
	if strings.Contains(out.String(), "USERS") {
		t.Error("--untracked shows users")
	}
}

func TestNoUntracked(t *testing.T) {
	r := Summarize("2026-10", "usage", []Line{{Principal: sts("bedrock-user-usage-a", "a@x.test"), Owner: "a@x.test", Cost: 1}},
		[]User{{Email: "a@x.test", LimitUSD: 10, PauseKnown: true, Pause: pause.Status{State: pause.Armed}}}, time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC))
	var out bytes.Buffer
	r.Write(&out, Sections{Tracked: true, Untracked: true})
	if r.HasUntracked() || !strings.Contains(out.String(), "Everyone used their personal role. Nothing to follow up.") {
		t.Fatal(out.String())
	}
}

func TestOtherIDs(t *testing.T) {
	us := []User{{Email: "a@x.test", Role: "bedrock-user-acme-a", LimitUSD: 10, PauseKnown: true, Pause: pause.Status{State: pause.Armed}}}
	lines := []Line{
		{Principal: sts("bedrock-user-acme-a", "a@x.test"), Owner: "a@x.test", Cost: 1},
		// a@x.test is also a user of the setup "beta": that spend is beta's, not acme's or untracked.
		{Principal: sts("bedrock-user-beta-a", "a@x.test"), Owner: "a@x.test", Cost: 2},
		{Principal: sts("bedrock-user-beta-b", "b@x.test"), Owner: "b@x.test", Cost: 3},
		// a@x.test's IAM user is tagged owner: its spend is a's (the budget counts it too).
		{Principal: "arn:aws:iam::" + acct + ":user/a.dev", Owner: "a@x.test", Cost: 0.5},
		// An IAM user without an owner tag stays untracked.
		{Principal: "arn:aws:iam::" + acct + ":user/ci", Cost: 0.25},
		// A personal role of acme that isn't configured stays untracked.
		{Principal: sts("bedrock-user-acme-c", "c@x.test"), Owner: "c@x.test", Cost: 4},
	}
	r := Summarize("2026-10", "acme", lines, us, time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC))
	if r.TrackedUSD != 1.5 || r.Users[0].SpentUSD != 1.5 || r.OtherIDsUSD != 5 || r.UntrackedUSD != 4.25 || len(r.Untracked) != 2 ||
		r.Untracked[0].UsedVia != "personal role without budget: bedrock-user-acme-c" || r.Untracked[1].UsedVia != "IAM user" {
		t.Fatalf("%+v", r)
	}
	var out bytes.Buffer
	r.Write(&out, Sections{Tracked: true, Untracked: true})
	if !strings.Contains(out.String(), "Other setups in this account (personal roles of other ids): $5.00") {
		t.Fatal(out.String())
	}
}

func TestPastMonthFromSnapshot(t *testing.T) {
	src := exportDir(t, map[string]string{"2026-09": "cur-last-month.parquet"})
	b, err := os.ReadFile(filepath.Join(fixtures, "snapshot-last-month.json"))
	if err != nil {
		t.Fatal(err)
	}
	snap, err := pause.ParseSnapshot(b)
	if err != nil {
		t.Fatal(err)
	}
	r := Summarize("2026-09", "usage", readAll(t, src, "2026-09"), UsersFromSnapshot(snap), time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC))
	if r.Current || r.TrackedUSD != 75 || r.UntrackedUSD != 1 {
		t.Fatalf("%+v", r)
	}
	if a := r.Users[0]; a.SpentUSD != 55 || a.UsedPercent != 110 || a.PauseText != "PAUSED (Sep 12)" || a.ForecastUSD != nil {
		t.Fatalf("a: %+v", a)
	}
	if c := r.Users[2]; c.PauseText != "PAUSED by hand (Sep 20: key leak)" || c.SpentUSD != 0 {
		t.Fatalf("c: %+v", c)
	}
	var out bytes.Buffer
	r.Write(&out, Sections{Tracked: true, Untracked: true})
	if strings.Contains(out.String(), "FORECAST") || !strings.Contains(out.String(), "2026-09 (final)") {
		t.Fatal(out.String())
	}
}

func TestMonths(t *testing.T) {
	src := exportDir(t, map[string]string{"2026-09": "cur-last-month.parquet", "2026-10": "cur-this-month.parquet"})
	now := time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)
	us := fixtureUsers()
	m := Combine([]MonthReport{
		Summarize("2026-09", "usage", readAll(t, src, "2026-09"), us, now),
		Summarize("2026-10", "usage", readAll(t, src, "2026-10"), us, now),
	})
	if len(m.Months) != 2 || m.Users[0].Who != "usage-a@example.test" || m.Users[0].TotalUSD != 68.25 {
		t.Fatalf("%+v", m.Users)
	}
	var sso Series
	for _, s := range m.Untracked {
		if s.Who == "usage-sso@example.test" {
			sso = s
		}
	}
	if sso.TotalUSD != 3.70 || sso.ByMonth["2026-09"] != 1 || sso.ByMonth["2026-10"] != 2.70 {
		t.Fatalf("sso: %+v", sso)
	}
	var out bytes.Buffer
	m.Write(&out, Sections{Tracked: true, Untracked: true})
	for _, s := range []string{"2026-09", "2026-10", "TOTAL", "68.25", "Tracked total", "93.45", "Untracked total"} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("missing %q in\n%s", s, out.String())
		}
	}
	// Names are left-aligned (numbers right-aligned).
	for _, line := range strings.Split(out.String(), "\n") {
		for _, name := range []string{"USERS", "usage-a@example.test", "Tracked total"} {
			if strings.Contains(line, name) && !strings.HasPrefix(line, name) {
				t.Errorf("%q not left-aligned: %q", name, line)
			}
		}
	}
}

func TestPerson(t *testing.T) {
	src := exportDir(t, map[string]string{"2026-10": "cur-this-month.parquet"})
	now := time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)
	lines := readAll(t, src, "2026-10")
	r := Summarize("2026-10", "usage", lines, fixtureUsers(), now)

	d := Person(r, lines, "usage-a@example.test")
	if d.User == nil || d.TotalUSD != 13.85 {
		t.Fatalf("%+v", d)
	}
	wantDays := []Amount{{"2026-10-01", 10}, {"2026-10-02", 3.25}, {"2026-10-05", 0.60}}
	if len(d.Days) != 3 || d.Days[0] != wantDays[0] || d.Days[1] != wantDays[1] || d.Days[2] != wantDays[2] {
		t.Fatalf("days %+v", d.Days)
	}
	if d.Models[0] != (Amount{sonnet, 11.35}) || d.Models[1] != (Amount{haiku, 2.50}) {
		t.Fatalf("models %+v", d.Models)
	}
	if len(d.Callers) != 2 || d.Callers[0].UsedVia != "personal role" || d.Callers[1].UsedVia != "SSO role PowerUser" {
		t.Fatalf("callers %+v", d.Callers)
	}

	d = Person(r, lines, "usage-sso@example.test")
	if d.User != nil || d.TotalUSD != 2.70 || len(d.Days) != 2 {
		t.Fatalf("%+v", d)
	}
	var out bytes.Buffer
	d.Write(&out)
	if !strings.Contains(out.String(), "Not a user with a budget") || !strings.Contains(out.String(), "2026-10-05") {
		t.Fatal(out.String())
	}
}

func TestClassify(t *testing.T) {
	for _, c := range []struct{ arn, owner, who, via string }{
		{sts("AWSReservedSSO_Admin_abc123", "x@y.z"), "", "x@y.z", "SSO role Admin"},
		{sts("AWSReservedSSO_Bedrock_Users_abc123", "x@y.z"), "", "x@y.z", "SSO role Bedrock_Users"},
		{sts("bedrock-user-x", "x@y.z"), "", "x@y.z", "personal role without owner tag: bedrock-user-x"},
		{sts("bedrock-user-x", "x@y.z"), "x@y.z", "x@y.z", "personal role without budget: bedrock-user-x"},
		{sts("app", "s"), "", "s", "role app"},
		{iamUser("bot"), "", "bot", "IAM user"},
		{"arn:aws:iam::1:root", "", "arn:aws:iam::1:root", "arn:aws:iam::1:root"},
	} {
		who, via := Classify(c.arn, c.owner)
		if who != c.who || via != c.via {
			t.Errorf("%s: got %q %q", c.arn, who, via)
		}
	}
}

func TestReadWebSearch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data", "BILLING_PERIOD=2026-10")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r := row(sts("bedrock-user-usage-a", "usage-a@example.test"), "usage-a@example.test", 0.007, "2026-10-01 09", "Amazon Bedrock AgentCore")
	r.Code, r.UsageType = "AmazonBedrockAgentCore", "USE1-WebSearch-Requests"
	writeParquet(t, filepath.Join(dir, "part-0.parquet"), []fixtureRow{r})
	lines := readAll(t, DirSource{Dir: filepath.Dir(filepath.Dir(dir))}, "2026-10")
	if len(lines) != 1 || lines[0].Model != WebSearchLabel {
		t.Fatalf("%+v", lines)
	}
}

func TestByProduct(t *testing.T) {
	armed := pause.Status{State: pause.Armed}
	us := []User{
		{Email: "a@x.test", Product: "web", LimitUSD: 10, PauseKnown: true, Pause: armed},
		{Email: "b@x.test", Product: "web", LimitUSD: 20, PauseKnown: true, Pause: armed},
		{Email: "c@x.test", Product: "data", LimitUSD: 50, PauseKnown: true, Pause: armed},
		{Email: "d@x.test", LimitUSD: 5},
	}
	lines := []Line{
		{Principal: sts("bedrock-user-p-a", "a@x.test"), Owner: "a@x.test", Cost: 1},
		{Principal: sts("bedrock-user-p-b", "b@x.test"), Owner: "b@x.test", Cost: 2},
		{Principal: sts("bedrock-user-p-c", "c@x.test"), Owner: "c@x.test", Cost: 5},
	}
	now := time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)
	r := Summarize("2026-10", "p", lines, us, now)
	if len(r.Products) != 3 {
		t.Fatalf("%+v", r.Products)
	}
	none, data, web := r.Products[0], r.Products[1], r.Products[2]
	if none.Product != NoProduct || none.Users != 1 || none.SpentUSD != 0 {
		t.Errorf("none: %+v", none)
	}
	if data.Product != "data" || data.Users != 1 || data.SpentUSD != 5 || data.UsedPercent != 10 {
		t.Errorf("data: %+v", data)
	}
	if web.Product != "web" || web.Users != 2 || web.LimitUSD != 30 || web.SpentUSD != 3 || web.UsedPercent != 10 ||
		web.ForecastUSD == nil || *web.ForecastUSD != 47 {
		t.Errorf("web: %+v", web)
	}
	var out bytes.Buffer
	r.Write(&out, Sections{Tracked: true, ByProduct: true})
	for _, s := range []string{"PRODUCTS", "web", "data", "Tracked total", "$8.00"} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("missing %q in\n%s", s, out.String())
		}
	}
	if strings.Contains(out.String(), "a@x.test") {
		t.Errorf("--by product lists users:\n%s", out.String())
	}

	prev := Summarize("2026-09", "p", lines[:1], us, now)
	m := Combine([]MonthReport{prev, r})
	out.Reset()
	m.Write(&out, Sections{Tracked: true, ByProduct: true})
	if len(m.Products) != 3 || m.Products[2].Who != "web" || m.Products[2].ByMonth["2026-09"] != 1 || m.Products[2].TotalUSD != 4 ||
		!strings.Contains(out.String(), "PRODUCTS") {
		t.Fatalf("%+v\n%s", m.Products, out.String())
	}
}

func TestByRegionAndModel(t *testing.T) {
	us := []User{
		{Email: "a@x.test", Product: "web", LimitUSD: 10},
		{Email: "b@x.test", Product: "data", LimitUSD: 20},
	}
	lines := []Line{
		{Principal: sts("bedrock-user-p-a", "a@x.test"), Owner: "a@x.test", Cost: 1, Region: "us-west-2", Model: sonnet},
		{Principal: sts("bedrock-user-p-a", "a@x.test"), Owner: "a@x.test", Cost: 2, Region: "eu-central-1", Model: haiku},
		{Principal: sts("bedrock-user-p-b", "b@x.test"), Owner: "b@x.test", Cost: 4, Model: sonnet},
	}
	now := time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)
	r := Summarize("2026-10", "p", lines, us, now)
	if want := []KeyRow{{UnknownRegion, 1, 4}, {"eu-central-1", 1, 2}, {"us-west-2", 1, 1}}; !reflect.DeepEqual(r.Regions, want) {
		t.Errorf("regions %+v", r.Regions)
	}
	if want := []KeyRow{{sonnet, 2, 5}, {haiku, 1, 2}}; !reflect.DeepEqual(r.Models, want) {
		t.Errorf("models %+v", r.Models)
	}
	// --product recomputes the splits from the users kept.
	web := r.Filter([]string{"web"})
	if want := []KeyRow{{"eu-central-1", 1, 2}, {"us-west-2", 1, 1}}; !reflect.DeepEqual(web.Regions, want) {
		t.Errorf("web regions %+v", web.Regions)
	}

	prev := Summarize("2026-09", "p", lines[:1], us, now)
	var out bytes.Buffer
	r.Write(&out, Sections{Tracked: true, By: "region", Compare: &prev})
	for _, s := range []string{"CALLED FROM REGION", "2026-09", "CHANGE", "us-west-2", "eu-central-1", "new", "+600.0%", "Called from region"} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("missing %q in\n%s", s, out.String())
		}
	}
	if strings.Contains(out.String(), "a@x.test") {
		t.Errorf("--by region lists users:\n%s", out.String())
	}
	out.Reset()
	Combine([]MonthReport{prev, r}).Write(&out, Sections{Tracked: true, By: "model"})
	if !strings.Contains(out.String(), "MODELS") || !strings.Contains(out.String(), haiku) {
		t.Errorf("months by model:\n%s", out.String())
	}
}

func TestChangeText(t *testing.T) {
	for _, c := range []struct {
		now, was float64
		want     string
	}{{12, 10, "+20.0%"}, {9, 10, "-10.0%"}, {3, 0, "new"}, {0, 0, "-"}, {0, 4, "-100.0%"}} {
		if got := ChangeText(c.now, c.was); got != c.want {
			t.Errorf("%v/%v: %q", c.now, c.was, got)
		}
	}
}

func TestCutToAndLabel(t *testing.T) {
	at := func(d int) Line { return Line{Start: time.Date(2026, 9, d, 5, 0, 0, 0, time.UTC), Cost: 1} }
	if got := CutTo([]Line{at(1), at(14), at(15), at(30)}, 14); len(got) != 2 || got[1].Start.Day() != 14 {
		t.Fatalf("%+v", got)
	}
	if l := (MonthReport{Month: "2026-09", Through: "2026-09-07"}).Label(); l != "2026-09 1-7" {
		t.Fatal(l)
	}
	for _, r := range []MonthReport{{Month: "2026-09"}, {Month: "2026-09", Current: true, Through: "2026-09-07"}} {
		if l := r.Label(); l != "2026-09" {
			t.Fatal(l)
		}
	}
}
