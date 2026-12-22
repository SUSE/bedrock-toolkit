package fleet

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/config"
)

func TestSetupFromBaselineModels(t *testing.T) {
	cfg := &config.Config{
		ID: "team1", Region: "us-east-1", Product: "platform",
		Models: []string{"eu.anthropic.claude-sonnet-4-5-20250929-v1:0"},
		Report: config.Report{Bucket: "central", Region: "us-east-1"},
	}
	s := SetupFrom(cfg, "v2.7.1")
	want := config.BaselineAllGeos()
	if !slices.Equal(s.BaselineModels, want) {
		t.Fatalf("SetupFrom BaselineModels = %v, want %v", s.BaselineModels, want)
	}
	r := Build(s, "111122223333", StatusActive, SourceApply, nil, time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC))
	if !slices.Equal(r.BaselineModels, want) {
		t.Fatalf("Report BaselineModels = %v, want %v", r.BaselineModels, want)
	}
}

func TestBuildPerUserOverrides(t *testing.T) {
	s := Setup{
		ID: "team1", Region: "us-east-1", Version: "v2.7.1", Product: "platform",
		Defaults:      Defaults{LimitUSD: 200, PauseAtPercent: 100, AlertAtPercent: []int{80}},
		IncludeEmails: true,
	}
	users := []User{
		// Matches all defaults: override fields must be omitted.
		{Email: "alice@example.com", Role: "bedrock-user-team1-alice", Kind: KindSSO,
			LimitUSD: 200, PauseAtPercent: 100, AlertAtPercent: []int{80}, Notify: []string{"alice@example.com"}},
		// Overrides limit, pause_at_percent, alert_at_percent, and notify.
		{Email: "bob@example.com", Role: "bedrock-user-team1-bob", Kind: KindSSO,
			LimitUSD: 450, PauseAtPercent: 90, AlertAtPercent: []int{50, 80}, Notify: []string{"bob@example.com", "mgr@example.com"}},
	}
	r := Build(s, "111122223333", StatusActive, SourceLambda, users, time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC))
	if len(r.People) != 2 {
		t.Fatalf("people len = %d", len(r.People))
	}
	alice, bob := r.People[0], r.People[1]
	if alice.PauseAtPercent != 0 || len(alice.AlertAtPercent) != 0 || len(alice.Notify) != 0 {
		t.Errorf("default user should omit overrides: %+v", alice)
	}
	if bob.PauseAtPercent != 90 || !slices.Equal(bob.AlertAtPercent, []int{50, 80}) || !slices.Equal(bob.Notify, []string{"bob@example.com", "mgr@example.com"}) {
		t.Errorf("custom user overrides wrong: %+v", bob)
	}
	// JSON serialization omits empty overrides on default user.
	b, err := json.Marshal(alice)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"pause_at_percent", "alert_at_percent", "notify"} {
		if strings.Contains(string(b), field) {
			t.Errorf("default user JSON should omit %s: %s", field, b)
		}
	}
}

func TestBuildConfigSnapshotAndEmailRedaction(t *testing.T) {
	limit := 450.0
	pauseAt := 90
	alerts := []int{50, 80}
	t0 := time.Date(2026, 5, 1, 12, 34, 56, 999, time.UTC)

	cfg := &config.Config{
		ID: "team1", DisplayID: "team-1", Account: "111122223333", Region: "us-east-1", Product: "platform",
		Models: []string{"eu.anthropic.claude-sonnet-4-5-20250929-v1:0"},
		Defaults: config.Defaults{
			Notify:                 "ops@example.com",
			AdditionalNotifyEmails: []string{"cc@example.com"},
		},
		CostExport: config.CostExport{Bucket: "bedrock-cur-111122223333-team1"},
		Report:     config.Report{Bucket: "central", Region: "us-east-1"},
		Users: []config.User{
			{
				Email:                  "alice@example.com",
				Name:                   "alice.smith",
				LimitUSD:               &limit,
				PauseAtPercent:         &pauseAt,
				AlertAtPercent:         &alerts,
				Notify:                 "lead@example.com",
				AdditionalNotifyEmails: []string{"extra@example.com"},
				IAMUser:                "alice@example.com",
			},
		},
	}

	// include_emails on (default): emails preserved, DisplayID used, AppliedAt truncated.
	snap, err := BuildConfigSnapshot(cfg, t0)
	if err != nil {
		t.Fatal(err)
	}
	if !snap.AppliedAt.Equal(t0.Truncate(time.Second)) {
		t.Errorf("AppliedAt = %v, want %v", snap.AppliedAt, t0.Truncate(time.Second))
	}
	for _, want := range []string{"id: team-1", "alice@example.com", "limit_usd: 450", "ops@example.com"} {
		if !strings.Contains(snap.YAML, want) {
			t.Errorf("include_emails=on YAML missing %q:\n%s", want, snap.YAML)
		}
	}

	// include_emails: false: every email and personal name is redacted, without mutating cfg.
	off := false
	cfg.Report.IncludeEmails = &off
	redacted, err := BuildConfigSnapshot(cfg, t0)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"alice@example.com", "alice.smith", "ops@example.com", "cc@example.com", "lead@example.com", "extra@example.com"} {
		if strings.Contains(redacted.YAML, leak) {
			t.Errorf("include_emails=false leaked %q:\n%s", leak, redacted.YAML)
		}
	}
	if !strings.Contains(redacted.YAML, "user-1@redacted") {
		t.Errorf("expected redacted placeholder in YAML:\n%s", redacted.YAML)
	}
	if cfg.Users[0].Email != "alice@example.com" || cfg.Defaults.Notify != "ops@example.com" {
		t.Errorf("BuildConfigSnapshot mutated input config: %+v", cfg.Users[0])
	}
}

func TestConfigSnapshotKey(t *testing.T) {
	if got := ConfigSnapshotKey(""); got != "bedrock-admin/snapshots/config.json" {
		t.Errorf("default key = %q", got)
	}
	if got := ConfigSnapshotKey("bedrock-admin/snapshots-team2/"); got != "bedrock-admin/snapshots-team2/config.json" {
		t.Errorf("custom key = %q", got)
	}
}
