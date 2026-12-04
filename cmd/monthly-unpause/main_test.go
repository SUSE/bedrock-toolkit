package main

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func TestSnapshotClient(t *testing.T) {
	cfg := aws.Config{Region: "eu-central-1"}
	if got := snapshotClient(cfg, "").Options().Region; got != "eu-central-1" {
		t.Fatalf("no SNAPSHOT_REGION: region %q, want the Lambda's", got)
	}
	if got := snapshotClient(cfg, "us-east-1").Options().Region; got != "us-east-1" {
		t.Fatalf("SNAPSHOT_REGION=us-east-1: region %q", got)
	}
}
