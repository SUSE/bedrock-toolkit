package fleetcli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/cliapp"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

func TestWriteFleet(t *testing.T) {
	now := time.Date(2025, 10, 21, 9, 0, 0, 0, time.UTC)
	var out bytes.Buffer
	a := &App{Base: &cliapp.Base{Out: &out}}
	_ = writeFleet(a, []fleet.Report{
		{Account: "111111111111", ID: "bedrock", Region: "us-east-1", Version: "v1.1.0", Status: fleet.StatusActive,
			ReportedAt: now.Add(-2 * time.Hour), Month: "2025-10", SpendUSD: 12.5, Users: fleet.Counts{Onboarded: 5, SetUp: 3, Paused: 1}},
		{Account: "222222222222", ID: "old", Status: fleet.StatusUninstalled, ReportedAt: now.Add(-72 * time.Hour), Month: "2025-10",
			SpendUSD: 99, Users: fleet.Counts{Onboarded: 0}},
	}, map[string]*usage.FleetUsage{"111111111111/bedrock.json": {Month: "2025-10",
		Products: []usage.FleetProduct{{Product: "a", ActiveUsers: 2, Onboarded: 3}, {Product: "b", ActiveUsers: 1, Onboarded: 2}}}}, nil, now)
	s := out.String()
	for _, want := range []string{"2h ago", "3d ago", "uninstalled", "1 installed setups: 5 onboarded, 3 set up, 1 paused; $12.50 this month.",
		"ACTIVE", " 3/5 ", "ACTIVE: users who spent"} {
		if !strings.Contains(s, want) {
			t.Errorf("lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "PRODUCT ") {
		t.Errorf("no product section when no report has a product:\n%s", s)
	}
	if strings.Contains(s, "NAME") || strings.Contains(s, "old default") {
		t.Errorf("no NAME column without names, no old default note:\n%s", s)
	}
}

func TestWriteFleetBudgetSpendNote(t *testing.T) {
	now := time.Date(2025, 10, 21, 9, 0, 0, 0, time.UTC)
	var out bytes.Buffer
	_ = writeFleet(&App{Base: &cliapp.Base{Out: &out}}, []fleet.Report{
		{Account: "111111111111", ID: "a", Status: fleet.StatusActive, ReportedAt: now, Month: "2025-10", SpendFrom: fleet.SpendFromUsage},
		{Account: "222222222222", ID: "b", Status: fleet.StatusActive, ReportedAt: now, Month: "2025-10"},
		{Account: "333333333333", ID: "gone", Status: fleet.StatusUninstalled, ReportedAt: now, Month: "2025-10"},
	}, nil, nil, now)
	if want := "Without current daily usage (222222222222/b) it's the users' budgets"; !strings.Contains(out.String(), want) {
		t.Errorf("lacks %q:\n%s", want, out.String())
	}
}

func TestWriteFleetNamesAndOldDefault(t *testing.T) {
	now := time.Date(2025, 10, 21, 9, 0, 0, 0, time.UTC)
	var out bytes.Buffer
	a := &App{Base: &cliapp.Base{Out: &out}}
	_ = writeFleet(a, []fleet.Report{
		{Account: "111111111111", ID: "bedrock", Product: "bedrock", Status: fleet.StatusActive, ReportedAt: now, Month: "2025-10"},
		{Account: "222222222222", ID: "team", Product: "longhorn", Status: fleet.StatusActive, ReportedAt: now, Month: "2025-10"},
	}, nil, map[string]string{"111111111111": "harvester-dev"}, now)
	s := out.String()
	for _, want := range []string{"NAME           ACCOUNT", "harvester-dev  111111111111", "-              222222222222",
		"Product bedrock is the old default and names no team: set product in the file of 111111111111/bedrock, then apply."} {
		if !strings.Contains(s, want) {
			t.Errorf("lacks %q:\n%s", want, s)
		}
	}
}

func TestWriteFleetProducts(t *testing.T) {
	now := time.Date(2025, 10, 21, 9, 0, 0, 0, time.UTC)
	var out bytes.Buffer
	a := &App{Base: &cliapp.Base{Out: &out}}
	_ = writeFleet(a, []fleet.Report{
		{Account: "111111111111", ID: "bedrock", Product: "harvester", Status: fleet.StatusActive, ReportedAt: now, Month: "2025-10",
			SpendUSD: 30, Users: fleet.Counts{Onboarded: 5, SetUp: 3},
			Products: []fleet.ProductSummary{
				{Product: "longhorn", Users: fleet.Counts{Onboarded: 4, SetUp: 2}, SpendUSD: 20},
				{Product: "harvester", Users: fleet.Counts{Onboarded: 1, SetUp: 1}, SpendUSD: 10},
			}},
		{Account: "222222222222", ID: "team", Product: "longhorn", Status: fleet.StatusActive, ReportedAt: now, Month: "2025-10",
			SpendUSD: 7, Users: fleet.Counts{Onboarded: 2, SetUp: 2}},
		{Account: "333333333333", ID: "old", Status: fleet.StatusActive, ReportedAt: now, Month: "2025-10",
			SpendUSD: 1, Users: fleet.Counts{Onboarded: 1}},
	}, nil, nil, now)
	s := out.String()
	for _, want := range []string{
		"harvester, longhorn",
		"PRODUCT    SETUPS  ONBOARDED  SET UP  PAUSED  SPEND (USD)\nlonghorn   2       6          4       0       27.00\nharvester  1       1          1       0       10.00\n-          1       1          0       0       1.00\n",
		"3 installed setups: 8 onboarded, 5 set up, 0 paused; $38.00 this month.",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("lacks %q:\n%s", want, s)
		}
	}
}

func TestWriteFleetListsNoUsers(t *testing.T) {
	on := true
	r := fleet.Report{Account: "111111111111", ID: "team", Status: fleet.StatusActive, Users: fleet.Counts{Onboarded: 1}, IncludeEmails: &on,
		People: []fleet.Person{{Email: "achen@example.com", Kind: fleet.KindSSO}}}
	for _, format := range []string{"text", "csv", "markdown"} {
		var out bytes.Buffer
		_ = writeFleet(&App{Base: &cliapp.Base{Out: &out}, fleetFormat: format}, []fleet.Report{r}, nil, nil, time.Now())
		if strings.Contains(out.String(), "@") {
			t.Errorf("%s lists users (that's --by user):\n%s", format, out.String())
		}
	}
}

const userNotes = "CALLED FROM: the regions the user called models from this month, as billed (the daily report only), the most spend first.\n" +
	"SPEND is the user's budget's this month; FORECAST the end of the month at the pace so far.\n"

func TestWriteFleetByUser(t *testing.T) {
	off := false
	reports := []fleet.Report{
		{Account: "222222222222", ID: "b", Status: fleet.StatusActive, Users: fleet.Counts{Onboarded: 2}, People: []fleet.Person{
			{Email: "zoe@example.com", Kind: fleet.KindSSO, Product: "rancher", SetUp: true},
			{Email: "achen@example.com", Kind: fleet.KindIAMUser, Product: "longhorn", Paused: true}}},
		{Account: "111111111111", ID: "a", Status: fleet.StatusActive, Users: fleet.Counts{Onboarded: 1}, Month: "2026-06",
			ReportedAt: time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC), People: []fleet.Person{
				{Email: "bkim@example.com", Kind: fleet.KindSSO, Product: "rancher", SetUp: true, SpendUSD: 10, LimitUSD: 50,
					Regions: []string{"us-west-2", "eu-west-1"}}}},
		{Account: "333333333333", ID: "c", Product: "rancher", Status: fleet.StatusActive, Users: fleet.Counts{Onboarded: 3}, IncludeEmails: &off},
		{Account: "444444444444", ID: "d", Status: fleet.StatusUninstalled, Users: fleet.Counts{Onboarded: 1},
			People: []fleet.Person{{Email: "gone@example.com"}}},
	}
	var out bytes.Buffer
	if err := writeFleetByUser(&App{Base: &cliapp.Base{Out: &out}}, reports, "", nil); err != nil {
		t.Fatal(err)
	}
	want := "ACCOUNT       ID  EMAIL              PRODUCT   KIND      SET UP  PAUSED  CALLED FROM          SPEND (USD)  LIMIT (USD)  FORECAST (USD)\n" +
		"111111111111  a   bkim@example.com   rancher   sso       yes     no      us-west-2,eu-west-1  10.00        50.00        20.00\n" +
		"222222222222  b   achen@example.com  longhorn  iam-user  no      yes     -                    0.00         -            -\n" +
		"222222222222  b   zoe@example.com    rancher   sso       yes     no      -                    0.00         -            -\n" +
		"\n3 users.\n" + userNotes +
		"1 setup (3 onboarded users) sends counts only, so its users aren't listed. Their admins opted out with include_emails: false under report: in bedrock.yaml. To list them, an admin removes that line and runs bedrock-admin apply.\n" +
		"  333333333333/c (3 onboarded)\n"
	if out.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", out.String(), want)
	}

	out.Reset()
	_ = writeFleetByUser(&App{Base: &cliapp.Base{Out: &out, JSON: true}}, reports, "longhorn", map[string]string{"222222222222": "dev"})
	var j FleetUsersJSON
	if err := json.Unmarshal(out.Bytes(), &j); err != nil || len(j.Users) != 1 || j.Users[0].Email != "achen@example.com" ||
		j.Users[0].Name != "dev" || j.Users[0].Account != "222222222222" || len(j.NotListed) != 0 {
		t.Errorf("--product longhorn --json: %+v %v\n%s", j, err, out.String())
	}

	for _, args := range [][]string{{"--by", "user"}, {"--by", "user", "--account", "111111111111", "--format", "csv"},
		{"--by", "user", "--account", "111111111111", "--month", "2026-01"}} {
		want := "--account"
		if len(args) > 4 {
			want = args[4]
		}
		if code, _, errs := run(t, append([]string{"report"}, args...)...); code == 0 || !strings.Contains(errs, want) {
			t.Errorf("%v: %d %s", args, code, errs)
		}
	}
}

func TestFleetInitFlags(t *testing.T) {
	if code, _, errs := run(t, "init", "--bucket", "b", "--org-id", "o-abcdefghij", "--accounts", "111111111111"); code == 0 || !strings.Contains(errs, "not both") {
		t.Errorf("both: %d %s", code, errs)
	}
	if code, _, errs := run(t, "init", "--bucket", "b", "--accounts", "12"); code == 0 || !strings.Contains(errs, "12-digit") {
		t.Errorf("bad account: %d %s", code, errs)
	}
}

func TestDefaultReportBucket(t *testing.T) {
	if got := DefaultReportBucket("111111111111"); got != "bedrock-reports-111111111111" {
		t.Error(got)
	}
}

func TestPickReportBucket(t *testing.T) {
	if _, err := pickReportBucket(nil, "111111111111"); err == nil || !strings.Contains(err.Error(), "no report bucket in account 111111111111") {
		t.Errorf("none: %v", err)
	}
	b, err := pickReportBucket([]reportBucket{{"r", "eu-west-1"}}, "111111111111")
	if err != nil || b != (reportBucket{"r", "eu-west-1"}) {
		t.Errorf("one: %v %v", b, err)
	}
	_, err = pickReportBucket([]reportBucket{{"a", "us-east-1"}, {"b", "eu-west-1"}}, "111111111111")
	if err == nil || !strings.Contains(err.Error(), "a (us-east-1), b (eu-west-1); pass --bucket") {
		t.Errorf("two: %v", err)
	}
}
func TestFleetClientRegion(t *testing.T) {
	dir := t.TempDir()
	awsCfg := filepath.Join(dir, "config")
	if err := os.WriteFile(awsCfg, []byte("[profile with-region]\nregion = eu-west-1\n[profile no-region]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", awsCfg)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "none"))
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	ctx := context.Background()
	for _, tc := range []struct {
		name, flag string
		file       *config.Config
		want       string
	}{
		{"flag wins", "ap-south-1", &config.Config{Profile: "with-region", Region: "us-west-2"}, "ap-south-1"},
		{"profile region before the file's", "", &config.Config{Profile: "with-region", Region: "us-west-2"}, "eu-west-1"},
		{"file region when the profile has none", "", &config.Config{Profile: "no-region", Region: "us-west-2"}, "us-west-2"},
		{"no -f and no profile region", "", nil, "us-east-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &App{Base: &cliapp.Base{FileCfg: tc.file}}
			if tc.file == nil {
				a.Profile = "no-region"
			}
			if got := a.ClientRegion(ctx, tc.flag); got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func fleetUsageFixture() ([]fleet.Report, map[string]*usage.FleetUsage) {
	reports := []fleet.Report{{Account: "1", ID: "a", Status: fleet.StatusActive}, {Account: "2", ID: "b", Status: fleet.StatusActive},
		{Account: "3", ID: "gone", Status: fleet.StatusUninstalled}}
	us := map[string]*usage.FleetUsage{
		"1/a.json": {Month: "2026-05", AsOf: "2026-05-13T22:00:00Z",
			Products: []usage.FleetProduct{{Product: "rancher", ActiveUsers: 2, Onboarded: 3, TrackedUSD: 10}, {Product: "suma", ActiveUsers: 1, Onboarded: 1, TrackedUSD: 1}},
			Days: []usage.FleetDay{
				{Date: "2026-05-01", ActiveUsers: 2, TrackedUSD: 4, Products: []usage.FleetProduct{{Product: "rancher", ActiveUsers: 1, TrackedUSD: 3}, {Product: "suma", ActiveUsers: 1, TrackedUSD: 1}}},
				{Date: "2026-05-13", ActiveUsers: 1, TrackedUSD: 7, Products: []usage.FleetProduct{{Product: "rancher", ActiveUsers: 1, TrackedUSD: 7}}}}},
		"3/gone.json": {Month: "2026-05", AsOf: "2026-05-13T20:00:00Z",
			Products: []usage.FleetProduct{{Product: "rancher", ActiveUsers: 1, Onboarded: 1, TrackedUSD: 5}},
			Days:     []usage.FleetDay{{Date: "2026-05-02", ActiveUsers: 1, TrackedUSD: 5, Products: []usage.FleetProduct{{Product: "rancher", ActiveUsers: 1, TrackedUSD: 5}}}}},
	}
	return reports, us
}

func TestWriteFleetUsage(t *testing.T) {
	now := time.Date(2026, 5, 14, 9, 0, 0, 0, time.UTC)
	reports, us := fleetUsageFixture()
	cases := []struct {
		by, product string
		want        []string
		not         []string
	}{
		{"product", "", []string{"Fleet usage in May 2026 (2 setups, AWS billing data up to May 13 22:00 UTC)",
			"PRODUCT  SETUPS  ACTIVE  SPEND (USD)\nrancher       2     3/4        15.00  ████████████████████████\nsuma          1     1/1         1.00  █▋\ntotal         2     4/5        16.00\n",
			"No daily data from 2/b"}, []string{"3/gone"}},
		{"product", "suma", []string{", product suma", "suma          1     1/1         1.00"}, []string{"rancher", "total"}},
		{"day", "", []string{"DATE        ACTIVE  SPEND (USD)", "2026-05-01       2        4.00 ", "2026-05-02       1        5.00 ",
			"2026-05-13       1        7.00*", "* still being billed"}, nil},
		{"day", "rancher", []string{"2026-05-01       1        3.00 "}, nil},
	}
	for _, c := range cases {
		var out bytes.Buffer
		a := &App{Base: &cliapp.Base{Out: &out}}
		if err := writeFleetUsage(a, fleetQuery{By: c.by, Product: c.product, Month: "2026-05"}, reports, us, nil, now); err != nil {
			t.Fatal(err)
		}
		for _, w := range c.want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("%s %s: lacks %q:\n%s", c.by, c.product, w, out.String())
			}
		}
		for _, w := range c.not {
			if strings.Contains(out.String(), w) {
				t.Errorf("%s %s: has %q:\n%s", c.by, c.product, w, out.String())
			}
		}
	}
	a := &App{Base: &cliapp.Base{Out: &bytes.Buffer{}}}
	if err := writeFleetUsage(a, fleetQuery{By: "day", Product: "nope", Month: "2026-05"}, reports, us, nil, now); err == nil || !strings.Contains(err.Error(), "known products: rancher, suma") {
		t.Errorf("unknown product: %v", err)
	}
	var out bytes.Buffer
	a = &App{Base: &cliapp.Base{Out: &out}}
	if err := writeFleetUsage(a, fleetQuery{By: "product", Product: "", Month: "2026-04"}, reports, nil, nil, now); err != nil || !strings.Contains(out.String(), "No setup sent daily usage for 2026-04") {
		t.Errorf("%v %s", err, out.String())
	}
}

func TestFleetUsageFlags(t *testing.T) {
	for _, args := range [][]string{{"--by", "users"}, {"--product", "x"}, {"--month", "2026-04"}, {"--by", "day", "--month", "26-04"},
		{"--by", "day", "--month", "2999-01"}, {"--by", "day", "--months", "3"}, {"--by", "month", "--months", "0"}, {"--by", "month", "--months", "25"}} {
		code, _, errs := run(t, append([]string{"report"}, args...)...)
		if code == 0 || !strings.Contains(errs, "--") {
			t.Errorf("%v: %d %s", args, code, errs)
		}
	}
}

func TestWriteFleetMonths(t *testing.T) {
	now := time.Date(2026, 5, 14, 9, 0, 0, 0, time.UTC)
	reports, us := fleetUsageFixture()
	byMonth := map[string]map[string]*usage.FleetUsage{"2026-05": us}
	var out bytes.Buffer
	a := &App{Base: &cliapp.Base{Out: &out}}
	if err := writeFleetMonths(a, fleetQuery{By: "month", Product: ""}, []string{"2026-04", "2026-05"}, reports, byMonth, now); err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"Fleet usage per month\n\nMONTH", "MONTH    SETUPS  ACTIVE  SPEND (USD)", "2026-04       0       -        0.00\n", "████\n\nACTIVE:",
		"2026-05       2     4/5       16.00*  ████████████████████████", "* this month, still being billed."} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("lacks %q:\n%s", w, out.String())
		}
	}
	out.Reset()
	if err := writeFleetMonths(a, fleetQuery{By: "month", Product: "suma"}, []string{"2026-05"}, reports, byMonth, now); err != nil || !strings.Contains(out.String(), ", product suma") ||
		!strings.Contains(out.String(), "2026-05       1     1/1        1.00*") {
		t.Errorf("product: %v\n%s", err, out.String())
	}
	if err := writeFleetMonths(a, fleetQuery{By: "month", Product: "nope"}, []string{"2026-05"}, reports, byMonth, now); err == nil || !strings.Contains(err.Error(), "known products: rancher, suma") {
		t.Errorf("unknown product: %v", err)
	}
}

func TestFleetReportShare(t *testing.T) {
	now := time.Date(2026, 5, 14, 9, 0, 0, 0, time.UTC)
	reports, us := fleetUsageFixture()
	reports[0].Product, reports[0].Month, reports[0].SpendUSD, reports[0].ReportedAt = "rancher", "2026-05", 11, now
	reports[0].Users = fleet.Counts{Onboarded: 4, SetUp: 3}
	byMonth := map[string]map[string]*usage.FleetUsage{"2026-05": us}
	cases := []struct {
		name, format string
		write        func(a *App) error
		want         []string
		not          []string
	}{
		{"setup csv", "csv", func(a *App) error { return writeFleet(a, reports, us, nil, now) },
			[]string{"ACCOUNT,ID,REGION,VERSION,PRODUCTS,ONBOARDED,SET UP,PAUSED,ACTIVE,SPEND (USD),FORECAST (USD),MONTH,REPORTED,STATUS\n",
				"1,a,,,rancher,4,3,0,3,11.00,11.00,2026-05,2026-05-14 09:00,active\n", "2,b,,,-,0,0,0,,0.00,,,0001-01-01 00:00,stale\n", "3,gone,,,-,0,0,0,1,0.00,,,"},
			[]string{"PRODUCT,", "installed setups", "ACTIVE:", "##"}},
		{"setup markdown", "markdown", func(a *App) error { return writeFleet(a, reports, us, nil, now) },
			[]string{"## Fleet report, May 14, 2026\n\n| ACCOUNT | ID |", "| --- | --- | --- | --- | --- | ---: |",
				"### Installed setups by product", "| rancher | 1 | 4 | 3 | 0 | 11.00 |", "- 2 installed setups:"},
			[]string{"ago", "3/4"}},
		{"product csv", "csv", func(a *App) error {
			return writeFleetUsage(a, fleetQuery{By: "product", Product: "", Month: "2026-05"}, reports, us, nil, now)
		},
			[]string{"PRODUCT,SETUPS,ACTIVE,ONBOARDED,SPEND (USD)\nrancher,2,3,4,15.00\nsuma,1,1,1,1.00\ntotal,2,4,5,16.00\n"},
			[]string{"█", "Fleet usage"}},
		{"day markdown", "markdown", func(a *App) error {
			return writeFleetUsage(a, fleetQuery{By: "day", Product: "", Month: "2026-05"}, reports, us, nil, now)
		},
			[]string{"## Fleet usage in May 2026\n", "| DATE | ACTIVE | SPEND (USD) | CUMULATIVE | PARTIAL |\n| --- | ---: | ---: | ---: | --- |",
				"| 2026-05-13 | 1 | 7.00 | 16.00 | yes |", "| 2026-05-01 | 2 | 4.00 | 4.00 |  |", "- No daily data from 2/b.",
				"- Forecast for the end of the month: $23.25."},
			[]string{"█", "*"}},
		{"month csv", "csv", func(a *App) error {
			return writeFleetMonths(a, fleetQuery{By: "month", Product: ""}, []string{"2026-04", "2026-05"}, reports, byMonth, now)
		},
			[]string{"MONTH,SETUPS,ACTIVE,ONBOARDED,SPEND (USD),PARTIAL\n2026-04,0,0,0,0.00,\n2026-05,2,4,5,16.00,yes\n"}, []string{"█"}},
	}
	for _, c := range cases {
		var out bytes.Buffer
		a := &App{Base: &cliapp.Base{Out: &out}, fleetFormat: c.format}
		if err := c.write(a); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		for _, w := range c.want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("%s: lacks %q:\n%s", c.name, w, out.String())
			}
		}
		for _, w := range c.not {
			if strings.Contains(out.String(), w) {
				t.Errorf("%s: has %q:\n%s", c.name, w, out.String())
			}
		}
	}
}

func TestFleetReportFormatFlag(t *testing.T) {
	for _, args := range [][]string{{"--format", "html"}, {"--format", "csv", "--json"}} {
		code, _, errs := run(t, append([]string{"report"}, args...)...)
		if code == 0 || !strings.Contains(errs, "--format") {
			t.Errorf("%v: %d %s", args, code, errs)
		}
	}
}

func TestWriteFleetMoved(t *testing.T) {
	now := time.Date(2025, 10, 21, 9, 0, 0, 0, time.UTC)
	var out bytes.Buffer
	_ = writeFleet(&App{Base: &cliapp.Base{Out: &out}}, []fleet.Report{
		{Account: "111111111111", ID: "new", Status: fleet.StatusActive, ReportedAt: now, Month: "2025-10", SpendUSD: 2, Users: fleet.Counts{Onboarded: 3}},
		{Account: "111111111111", ID: "old", Status: fleet.StatusMoved, MovedTo: "new", ReportedAt: now, Month: "2025-10", SpendUSD: 5, Users: fleet.Counts{Onboarded: 3}},
	}, nil, nil, now)
	s := out.String()
	for _, want := range []string{"moved to new", "1 installed setups: 3 onboarded, 0 set up, 0 paused; $2.00 this month."} {
		if !strings.Contains(s, want) {
			t.Errorf("lacks %q:\n%s", want, s)
		}
	}
}

func TestWriteFleetHiddenNote(t *testing.T) {
	now := time.Date(2025, 12, 2, 9, 0, 0, 0, time.UTC)
	var out bytes.Buffer
	_ = writeFleet(&App{Base: &cliapp.Base{Out: &out}, fleetHidden: 1}, nil, nil, nil, now)
	if want := "No installed setups. 1 uninstalled or moved setups from earlier months are hidden; --all shows them."; !strings.Contains(out.String(), want) {
		t.Errorf("lacks %q:\n%s", want, out.String())
	}
}

func TestWriteFleetShowAppliedBy(t *testing.T) {
	now := time.Date(2026, 12, 21, 11, 42, 0, 0, time.UTC)
	yes, no := true, false
	t.Run("lists all entries", func(t *testing.T) {
		var out bytes.Buffer
		r := fleet.Report{
			Account: "671343804549", ID: "kernelcorearch", Region: "us-east-1", Version: "v2.7.1",
			Status: fleet.StatusActive, Source: "lambda", ReportedAt: now.Add(-2 * time.Hour),
			Month: "2026-12", IncludeEmails: &yes,
			AppliedBy: []fleet.Applier{
				{Identity: "mbenes@suse.com", ARN: "arn:aws:iam::671343804549:role/AWSReservedSSO_AWSAdministratorAccess_7a4c2f9e", AppliedAt: now.Add(-2 * time.Hour), Version: "v2.7.1"},
				{Identity: "ci-bot", ARN: "arn:aws:iam::671343804549:user/ops/ci-bot", AppliedAt: now.Add(-72 * time.Hour), Version: "v2.7.1"},
			},
		}
		if err := writeFleetShow(&App{Base: &cliapp.Base{Out: &out}}, fleet.Detail(r, nil, nil, "2026-12", "2026-11", now), "", now); err != nil {
			t.Fatal(err)
		}
		s := out.String()
		for _, want := range []string{
			"Last applied by",
			"mbenes@suse.com (AWSAdministratorAccess (SSO), 2h ago, v2.7.1)",
			"ci-bot (ci-bot (user), 3d ago, v2.7.1)",
		} {
			if !strings.Contains(s, want) {
				t.Errorf("missing %q in:\n%s", want, s)
			}
		}
	})
	t.Run("include_emails false", func(t *testing.T) {
		var out bytes.Buffer
		r := fleet.Report{
			Account: "111122223333", ID: "rancher-qa", Region: "eu-central-1", Version: "v2.7.1",
			Status: fleet.StatusActive, Source: "lambda", ReportedAt: now.Add(-2 * time.Hour),
			Month: "2026-12", IncludeEmails: &no,
		}
		if err := writeFleetShow(&App{Base: &cliapp.Base{Out: &out}}, fleet.Detail(r, nil, nil, "2026-12", "2026-11", now), "", now); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "not recorded (include_emails: false)") {
			t.Errorf("missing include_emails note in:\n%s", out.String())
		}
	})
}

func TestFleetPinnedColumns(t *testing.T) {
	r := fleet.Report{Account: "111111111111", ID: "team", Status: fleet.StatusActive, Users: fleet.Counts{Onboarded: 1},
		People: []fleet.Person{{Email: "achen@example.com", Kind: fleet.KindSSO, Product: "longhorn", SetUp: true}}}
	names := map[string]string{"111111111111": "dev"}
	header := func(out string) string {
		for _, l := range strings.Split(out, "\n") {
			if f := strings.Fields(l); slices.Contains(f, "STATUS") || slices.Contains(f, "KIND") {
				return f[0]
			}
		}
		return ""
	}

	var out bytes.Buffer
	a := &App{Base: &cliapp.Base{Out: &out}, fleetFormat: "text", fleetPinned: pinnedColumns("user", []string{"111111111111"}, []string{"team"}, "longhorn")}
	_ = writeFleetByUser(a, []fleet.Report{r}, "longhorn", names)
	want := "EMAIL              KIND  SET UP  PAUSED  CALLED FROM  SPEND (USD)  LIMIT (USD)  FORECAST (USD)\n" +
		"achen@example.com  sso   yes     no      -            0.00         -            -\n\n1 user.\n" + userNotes
	if out.String() != want {
		t.Errorf("--by user, one account, id and product: got\n%s\nwant\n%s", out.String(), want)
	}

	out.Reset()
	a.fleetPinned = pinnedColumns("user", []string{"111111111111", "222222222222"}, nil, "")
	_ = writeFleetByUser(a, []fleet.Report{r}, "", names)
	if h := header(out.String()); h != "NAME" {
		t.Errorf("--by user, two accounts: first column %q, want NAME\n%s", h, out.String())
	}

	for _, tc := range []struct {
		format, first string
	}{{"text", "REGION"}, {"markdown", "NAME"}} {
		out.Reset()
		a := &App{Base: &cliapp.Base{Out: &out}, fleetFormat: tc.format, fleetPinned: pinnedColumns("setup", []string{"111111111111"}, []string{"team"}, "")}
		_ = writeFleet(a, []fleet.Report{r}, nil, names, time.Now())
		if !strings.Contains(out.String(), tc.first) || (tc.format == "text" && header(out.String()) != tc.first) ||
			(tc.format == "markdown" && !strings.Contains(out.String(), "| NAME | ACCOUNT | ID |")) {
			t.Errorf("--by setup %s, one account and id: want first column %s:\n%s", tc.format, tc.first, out.String())
		}
	}
}

func TestWriteFleetShow(t *testing.T) {
	now := time.Date(2026, 5, 14, 9, 0, 0, 0, time.UTC)
	reports, us := fleetUsageFixture()
	r := reports[0]
	r.Region, r.Version, r.Source, r.ReportedAt, r.Month, r.SpendUSD = "us-west-2", "1.2.0", "daily", now.Add(-time.Hour), "2026-05", 11
	r.Users = fleet.Counts{Onboarded: 1, SetUp: 1}
	r.People = []fleet.Person{{Email: "achen@example.com", Kind: fleet.KindSSO, Product: "rancher", SetUp: true, SpendUSD: 6.5, LimitUSD: 50,
		Regions: []string{"us-east-1"}}}
	prev := &usage.FleetUsage{Month: "2026-04", Days: []usage.FleetDay{{Date: "2026-04-01", TrackedUSD: 2}, {Date: "2026-04-20", TrackedUSD: 8}}}
	d := fleet.Detail(r, us["1/a.json"], prev, "2026-05", "2026-04", now)
	var out bytes.Buffer
	if err := writeFleetShow(&App{Base: &cliapp.Base{Out: &out}}, d, "dev", now); err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"1/a (dev)\n", "Region          us-west-2", "Models          any allowed model",
		"Data retention  unknown (bedrock-admin before data_retention)",
		"May 2026: $11.00 tracked", "; April 2026 (days 1-14): $2.00 (+450.0%)",
		"DATE         ACTIVE  SPEND (USD)  CUMULATIVE  APR 2026 CUMULATIVE", "2026-05-13*  1       7.00         11.00       2.00",
		"CALLED FROM", "MODEL", "achen@example.com  rancher  sso   yes     no      us-east-1    6.50         50.00", "1 user."} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("lacks %q:\n%s", w, out.String())
		}
	}
	cur := *us["1/a.json"]
	cur.AsOf = "2026-05-10T18:00:00Z"
	out.Reset()
	if err := writeFleetShow(&App{Base: &cliapp.Base{Out: &out}}, fleet.Detail(r, &cur, nil, "2026-05", "", now), "dev", now); err != nil {
		t.Fatal(err)
	}
	if w := "May 2026: $11.00 tracked; later spend is missing: the daily run hasn't reported since May 10; check the errors of its daily-run Lambda in that account (CloudWatch log group /aws/lambda/bedrock-monthly-unpause-a)"; !strings.Contains(out.String(), w) || strings.Contains(out.String(), "forecast $") {
		t.Errorf("a stopped daily run: no %q, or a forecast:\n%s", w, out.String())
	}
}

func TestFleetShowArg(t *testing.T) {
	code, _, errs := run(t, "show", "111122223333")
	if code == 0 || !strings.Contains(errs, "want <account>/<id>") {
		t.Errorf("%d %s", code, errs)
	}
	// The flags are checked before any AWS call; show has no --months.
	code, _, errs = run(t, "show", "111122223333/team-a", "--month", "2999-01")
	if code == 0 || !strings.Contains(errs, "--month 2999-01 is in the future") {
		t.Errorf("%d %s", code, errs)
	}
}

func TestWriteFleetStoppedDailyRun(t *testing.T) {
	now := time.Date(2025, 12, 1, 9, 0, 0, 0, time.UTC)
	var out bytes.Buffer
	reports := []fleet.Report{
		{Account: "111111111111", ID: "ok", Status: fleet.StatusActive, Source: fleet.SourceLambda, ReportedAt: now.Add(-2 * time.Hour), Month: "2025-12"},
		// The daily run stopped on Nov 4; a manual apply on Nov 30 refreshed only the report.
		{Account: "222222222222", ID: "cpqa", Status: fleet.StatusActive, Source: fleet.SourceApply, Version: "1.2.0",
			ReportedAt: time.Date(2025, 11, 30, 15, 13, 0, 0, time.UTC), Month: "2025-11"},
	}
	us := map[string]*usage.FleetUsage{"111111111111/ok.json": {Month: "2025-12", UpdatedAt: now.Add(-2 * time.Hour).Format(time.RFC3339)}}
	own := map[string]*usage.FleetUsage{"222222222222/cpqa.json": {Month: "2025-11", AsOf: "2025-11-03T18:00:00Z", UpdatedAt: "2025-11-04T15:01:00Z"}}
	summary, stats := fleetSetupStats(reports, us, nil, "", fleet.Pick{}, now)
	if err := writeFleetSetups(&App{Base: &cliapp.Base{Out: &out}}, fleetSetups{Reports: reports, Usage: us, Summary: summary, Stats: stats, Own: own}, now); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	for _, want := range []string{"daily run stopped",
		"daily run stopped: 222222222222/cpqa: the daily run hasn't reported since Nov 4 (its last report, on Nov 30, came from bedrock-admin apply 1.2.0); check the errors of its daily-run Lambda in that account (CloudWatch log group /aws/lambda/bedrock-monthly-unpause-cpqa)"} {
		if !strings.Contains(s, want) {
			t.Errorf("lacks %q:\n%s", want, s)
		}
	}
	if strings.Count(s, "daily run stopped") != 2 {
		t.Errorf("only cpqa is stopped:\n%s", s)
	}
}
