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
