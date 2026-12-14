package pause

import (
	"context"
	"testing"
	"time"
)

func TestParseBudgetName(t *testing.T) {
	cases := []struct {
		name, subject, msg, want string
	}{
		{
			"subject",
			"AWS Budgets: bedrock-t-dave has exceeded your alert threshold",
			"Budget Name: bedrock-t-dave\nActual Amount: $55.00",
			"bedrock-t-dave",
		},
		{
			"message only",
			"AWS Budget Notification",
			"AWS Account 123456789012\nBudget Name: bedrock-t-alice\nBudget Type: COST",
			"bedrock-t-alice",
		},
		{
			"wrong setup id",
			"AWS Budgets: bedrock-other-dave has exceeded",
			"Budget Name: bedrock-other-dave",
			"",
		},
		{
			"unrelated",
			"Hello",
			"No budget here",
			"",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseBudgetName(tc.subject, tc.msg, "t"); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCheckAndPause(t *testing.T) {
	ctx := context.Background()

	t.Run("pauses role and managed IAM user when spend >= trigger", func(t *testing.T) {
		f := newFake()
		f.snsUser("dave", "dave@acme.com", "50.0", "52.50", 100)
		f.withTrustIAMUser("bedrock-user-t-dave", "dave.dev")
		m := manager(f)

		res, err := m.CheckAndPause(ctx, "bedrock-t-dave")
		if err != nil || res.Action != "paused" {
			t.Fatalf("got %+v %v", res, err)
		}
		if !f.deny["bedrock-user-t-dave"] || !f.deny["user/dave.dev"] {
			t.Fatalf("deny not attached: %+v", f.deny)
		}
		if f.tags["bedrock-user-t-dave"][TagBudgetPausedAt] == "" {
			t.Fatal("TagBudgetPausedAt not set")
		}
		// Idempotent on second delivery.
		res, err = m.CheckAndPause(ctx, "bedrock-t-dave")
		if err != nil || res.Action != "already-paused" {
			t.Fatalf("second call: got %+v %v", res, err)
		}
	})

	t.Run("ignores when live spend < trigger", func(t *testing.T) {
		f := newFake()
		f.snsUser("alice", "alice@acme.com", "50.0", "40.0", 100)
		m := manager(f)

		res, err := m.CheckAndPause(ctx, "bedrock-t-alice")
		if err != nil || res.Action != "skipped-under-limit" {
			t.Fatalf("got %+v %v", res, err)
		}
		if f.deny["bedrock-user-t-alice"] {
			t.Fatal("should not pause under trigger")
		}
	})

	t.Run("skips when unpaused for current month", func(t *testing.T) {
		f := newFake()
		f.snsUser("carol", "carol@acme.com", "50.0", "65.0", 100)
		f.tags["bedrock-user-t-carol"][TagUnpausedForMonth] = now.UTC().Format("2006-01")
		m := manager(f)

		res, err := m.CheckAndPause(ctx, "bedrock-t-carol")
		if err != nil || res.Action != "skipped-off-for-month" {
			t.Fatalf("got %+v %v", res, err)
		}
		if f.deny["bedrock-user-t-carol"] {
			t.Fatal("should not pause when off for month")
		}
	})

	t.Run("ignores wrong setup id", func(t *testing.T) {
		f := newFake()
		f.snsUserIn("other", "dave", "dave@acme.com", "50.0", "60.0", 100)
		m := manager(f)

		res, err := m.CheckAndPause(ctx, "bedrock-other-dave")
		if err != nil || res.Action != "ignored-foreign-budget" {
			t.Fatalf("got %+v %v", res, err)
		}
		if f.deny["bedrock-user-other-dave"] {
			t.Fatal("must not touch another setup")
		}
	})
}

func TestTagBasedUnpauseAndMonthlyReset(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	f.snsUser("dave", "dave@acme.com", "50.0", "55.0", 100)
	f.withTrustIAMUser("bedrock-user-t-dave", "dave.dev")
	f.snsUser("erin", "erin@acme.com", "50.0", "55.0", 100)
	f.withTrustIAMUser("bedrock-user-t-erin", "erin.dev")
	f.snsUser("carol", "carol@acme.com", "50.0", "60.0", 100)
	m := manager(f)

	// Pause dave via budget SNS, erin via budget + manual, carol via budget then unpause mid-month.
	if _, err := m.CheckAndPause(ctx, "bedrock-t-dave"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CheckAndPause(ctx, "bedrock-t-erin"); err != nil {
		t.Fatal(err)
	}
	if err := m.Pause(ctx, "bedrock-user-t-erin", []string{"erin.dev"}, "admin", "key leak"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CheckAndPause(ctx, "bedrock-t-carol"); err != nil {
		t.Fatal(err)
	}
	res, err := m.Unpause(ctx, "bedrock-user-t-carol", "bedrock-t-carol", nil, "admin", "approved")
	if err != nil || res != TurnedOff {
		t.Fatalf("unpause carol: %q %v", res, err)
	}
	st, err := m.Status(ctx, "bedrock-user-t-carol", "bedrock-t-carol")
	if err != nil || st.State != Off || f.deny["bedrock-user-t-carol"] {
		t.Fatalf("carol status: %+v %v deny=%v", st, err, f.deny["bedrock-user-t-carol"])
	}

	// Monthly reset on the 1st of next month.
	m.Now = func() time.Time { return time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC) }
	var saved Snapshot
	if _, err := m.Monthly(ctx, func(_ context.Context, s Snapshot) error { saved = s; return nil }); err != nil {
		t.Fatal(err)
	}
	if saved.Month != "2026-11" || len(saved.Users) != 3 {
		t.Fatalf("snapshot: %+v", saved)
	}
	if f.deny["bedrock-user-t-dave"] || f.deny["user/dave.dev"] {
		t.Fatal("dave should be unpaused on 1st")
	}
	if f.tags["bedrock-user-t-dave"][TagBudgetPausedAt] != "" {
		t.Fatal("dave TagBudgetPausedAt should be cleared")
	}
	if f.tags["bedrock-user-t-carol"][TagUnpausedForMonth] != "" {
		t.Fatal("carol TagUnpausedForMonth should be cleared")
	}
	if !f.deny["bedrock-user-t-erin"] || !f.deny["user/erin.dev"] {
		t.Fatal("erin manual pause must survive monthly reset")
	}
}

func TestEnforceDiscoveredSafetyNet(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	f.snsUser("over", "over@acme.com", "50.0", "55.0", 100)
	f.withTrustIAMUser("bedrock-user-t-over", "over.dev")
	f.snsUser("under", "under@acme.com", "50.0", "20.0", 100)
	f.snsUser("off", "off@acme.com", "50.0", "70.0", 100)
	f.tags["bedrock-user-t-off"][TagUnpausedForMonth] = now.UTC().Format("2006-01")
	m := manager(f)

	_, discovered, err := m.TakeSnapshot(ctx, now.UTC().Format("2006-01"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := m.EnforceDiscovered(ctx, discovered)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Paused) != 1 || res.Paused[0] != "bedrock-t-over" {
		t.Fatalf("paused = %v, want [bedrock-t-over]", res.Paused)
	}
	if !f.deny["bedrock-user-t-over"] || !f.deny["user/over.dev"] {
		t.Fatal("over user + IAM user must be paused")
	}
	if f.deny["bedrock-user-t-under"] || f.deny["bedrock-user-t-off"] {
		t.Fatal("under and off users must not be paused")
	}
}
