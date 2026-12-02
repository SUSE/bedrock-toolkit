package account

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	etypes "github.com/aws/aws-sdk-go-v2/service/bcmdataexports/types"

	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
)

func TestShared(t *testing.T) {
	e := &Env{Cfg: &config.Config{ID: "teamb", CostExport: config.CostExport{SharedWith: "teama"}}}
	for _, tc := range []struct {
		exists bool
		id     string
		op     plan.Op
		want   string
	}{
		{false, "", plan.Conflict, "apply id teama first"},
		{true, "", plan.Conflict, "without a bedrock-admin:id tag"},
		{true, "teama", plan.Info, "shared with teama"},
		{true, "teamc", plan.Info, "shared with teamc"},
	} {
		it := &plan.Item{}
		e.shared(it, tc.exists, tc.id)
		if it.Op != tc.op || !strings.Contains(it.Status, tc.want) {
			t.Errorf("shared(%v, %q) = %s %q", tc.exists, tc.id, it.Op, it.Status)
		}
	}
}

func TestGuardShared(t *testing.T) {
	for _, tc := range []struct {
		name   string
		op     plan.Op
		users  []string
		change string
		wantOp plan.Op
		want   string
	}{
		{"not shared", plan.Update, nil, "changing its destination", plan.Update, ""},
		{"ok", plan.OK, []string{"teamb", "teamc"}, "", plan.OK, "ok (shared with teamb, teamc)"},
		{"redirect", plan.Update, []string{"teamb"}, "changing its destination", plan.Conflict, "ids teamb read this cost export"},
		{"rename", plan.Create, []string{"teamb"}, "renaming bedrock-cur-teama", plan.Conflict, "renaming bedrock-cur-teama would break them"},
		{"other drift", plan.Update, []string{"teamb"}, "", plan.Update, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			it := &plan.Item{Op: tc.op, Status: "ok"}
			guardShared(it, tc.users, tc.change)
			if it.Op != tc.wantOp || !strings.Contains(it.Status, tc.want) {
				t.Fatalf("got %s %q", it.Op, it.Status)
			}
			if tc.wantOp == plan.Conflict && it.Apply != nil {
				t.Fatal("conflict keeps its apply")
			}
		})
	}
}

func TestDestinationDiff(t *testing.T) {
	dest := func(bucket, prefix string) *etypes.Export {
		return &etypes.Export{DestinationConfigurations: &etypes.DestinationConfigurations{S3Destination: &etypes.S3Destination{
			S3Bucket: aws.String(bucket), S3Prefix: aws.String(prefix), S3Region: aws.String("us-east-1")}}}
	}
	if d := destinationDiff(dest("b", "cur"), dest("b", "cur")); len(d) != 0 {
		t.Errorf("same destination: %v", d)
	}
	if d := destinationDiff(dest("a", "cur"), dest("b", "x")); len(d) != 2 || !strings.HasPrefix(d[0], "bucket a → b") {
		t.Errorf("diff: %v", d)
	}
	if d := destinationDiff(&etypes.Export{}, dest("b", "cur")); len(d) != 1 || d[0] != "destination missing" {
		t.Errorf("missing: %v", d)
	}
}

func TestHandOver(t *testing.T) {
	e := &Env{Cfg: &config.Config{ID: "teama"}}
	it := e.handOver("cost export bedrock-cur-teama", []string{"teamb", "teamc"}, nil)
	if it.Op != plan.Update || it.Details[0] != "keep for ids teamb, teamc; tag bedrock-admin:id=teamb" {
		t.Fatalf("%+v", it)
	}
	u, err := e.readersIfOwned("teamb", func() ([]string, error) { t.Fatal("read for a resource it doesn't own"); return nil, nil })
	if err != nil || u != nil {
		t.Fatalf("not owned: %v %v", u, err)
	}
}
