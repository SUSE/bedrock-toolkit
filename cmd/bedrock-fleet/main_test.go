package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPolicy(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), []string{"policy", "--bucket", "bedrock-reports-111122223333", "--region", "us-west-2", "--account", "111122223333"}, &out, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"arn:aws:s3:::bedrock-reports-111122223333/*"`, `"arn:aws:sqs:us-west-2:111122223333:bedrock-events-bedrock-reports-111122223333"`, `"sqs:DeleteMessage"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %s:\n%s", want, out.String())
		}
	}
	for _, deny := range []string{"PutObject", "DeleteObject", "SendMessage", `"s3:*"`} {
		if strings.Contains(out.String(), deny) {
			t.Errorf("grants %s", deny)
		}
	}
	out.Reset()
	if err := run(context.Background(), []string{"policy", "--bucket", "b", "--events=false"}, &out, nil); err != nil || strings.Contains(out.String(), "sqs") {
		t.Errorf("pull only: %v\n%s", err, out.String())
	}
	if err := run(context.Background(), []string{"policy", "--bucket", "b"}, &out, nil); err == nil {
		t.Error("events without region and account")
	}
	out.Reset()
	if err := run(context.Background(), []string{"policy", "--bucket", "b", "--region", "us-west-2", "--account", "111122223333", "--db-resource-id", "db-ABC"}, &out, nil); err != nil ||
		!strings.Contains(out.String(), `"arn:aws:rds-db:us-west-2:111122223333:dbuser:db-ABC/fleet_app"`) {
		t.Errorf("IAM database: %v\n%s", err, out.String())
	}
}

func TestDBSetupIAMNeedsPostgres(t *testing.T) {
	env := map[string]string{"BEDROCK_FLEET_DATABASE_URL": "sqlite:x.db"}
	if err := run(context.Background(), []string{"db", "setup-iam"}, &bytes.Buffer{}, func(k string) string { return env[k] }); err == nil || !strings.Contains(err.Error(), "postgres://") {
		t.Errorf("sqlite: %v", err)
	}
	if err := run(context.Background(), []string{"db"}, &bytes.Buffer{}, func(string) string { return "" }); err == nil {
		t.Error("db without a subcommand")
	}
}

func TestIAMTokenRegion(t *testing.T) {
	for host, want := range map[string]string{
		"fleet.abc123.eu-central-1.rds.amazonaws.com":       "eu-central-1",
		"fleet.cluster-abc.us-gov-west-1.rds.amazonaws.com": "us-gov-west-1",
		"fleet.abc123.cn-northwest-1.rds.amazonaws.com.cn":  "cn-northwest-1",
		"db.example.com": "",
	} {
		got := ""
		if m := rdsHostRE.FindStringSubmatch(host); m != nil {
			got = m[1]
		}
		if got != want {
			t.Errorf("%s: %q, want %q", host, got, want)
		}
	}
}

func TestQueueRegion(t *testing.T) {
	if got := queueRegion("https://sqs.eu-west-1.amazonaws.com/111122223333/q"); got != "eu-west-1" {
		t.Errorf("got %q", got)
	}
	if got := queueRegion(""); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestServeChecksConfig(t *testing.T) {
	err := run(context.Background(), nil, nil, func(string) string { return "" })
	if err == nil || !strings.Contains(err.Error(), "BEDROCK_FLEET_BUCKET") {
		t.Errorf("got %v", err)
	}
}

type fakePruner struct {
	mu     sync.Mutex
	calls  []time.Time
	err    error
	called chan struct{}
}

func (f *fakePruner) PruneAudit(_ context.Context, before time.Time, batch int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, before)
	if len(f.calls) == 3 {
		close(f.called)
	}
	return 4, f.err
}

func TestPruneAudit(t *testing.T) {
	f := &fakePruner{called: make(chan struct{}), err: errors.New("db down")}
	var logs bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	start := time.Now()
	go func() {
		pruneAudit(ctx, f, 48*time.Hour, time.Millisecond, slog.New(slog.NewTextHandler(&logs, nil)))
		close(done)
	}()
	// It prunes at once and keeps going after an error.
	select {
	case <-f.called:
	case <-time.After(5 * time.Second):
		t.Fatal("not pruned three times")
	}
	cancel()
	<-done
	f.mu.Lock()
	defer f.mu.Unlock()
	if cut := start.Add(-48 * time.Hour); f.calls[0].Before(cut.Add(-time.Second)) || f.calls[0].After(cut.Add(time.Second)) {
		t.Errorf("cutoff %v, want about %v", f.calls[0], cut)
	}
	if !strings.Contains(logs.String(), "db down") {
		t.Errorf("error not logged: %s", logs.String())
	}
}
