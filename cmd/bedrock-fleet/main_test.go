package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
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
