package account

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bcmdataexports"
	etypes "github.com/aws/aws-sdk-go-v2/service/bcmdataexports/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	ltypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	stypes "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

type fakeLambdaReader struct {
	buckets map[string]string
}

func (f fakeLambdaReader) GetFunctionConfiguration(_ context.Context, in *lambda.GetFunctionConfigurationInput, _ ...func(*lambda.Options)) (*lambda.GetFunctionConfigurationOutput, error) {
	name := aws.ToString(in.FunctionName)
	b, ok := f.buckets[name]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "ResourceNotFoundException", Message: "not found"}
	}
	return &lambda.GetFunctionConfigurationOutput{
		Environment: &ltypes.EnvironmentResponse{Variables: map[string]string{EnvSnapshotBucket: b}},
	}, nil
}

type fakeS3Lister struct {
	keys []string
	err  error
}

func (f fakeS3Lister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if f.err != nil {
		return nil, f.err
	}
	pre := aws.ToString(in.Prefix)
	var out []stypes.Object
	for _, k := range f.keys {
		if strings.HasPrefix(k, pre) {
			out = append(out, stypes.Object{Key: aws.String(k)})
			if in.MaxKeys != nil && len(out) >= int(*in.MaxKeys) {
				break
			}
		}
	}
	return &s3.ListObjectsV2Output{Contents: out}, nil
}

func TestBucketUsers(t *testing.T) {
	ctx := context.Background()
	l := fakeLambdaReader{buckets: map[string]string{
		policy.LambdaName("team1"): "b-owner",
		policy.LambdaName("team2"): "b-owner",
		policy.LambdaName("other"): "b-other",
		policy.LambdaName("dead"):  "b-owner",
	}}
	s := fakeS3Lister{keys: []string{
		// Owner's own prefixes must be ignored.
		"bedrock-admin/snapshots-team1/2026-12.json",
		"bedrock-admin/usage/team1/user/2026-12.json",
		// team3 has no Lambda, only snapshot prefix.
		"bedrock-admin/snapshots-team3/2026-12.json",
		// team4 has no Lambda, only usage prefix.
		"bedrock-admin/usage/team4/role/2026-12.json",
		// team2 has both Lambda and snapshot prefix: must appear once.
		"bedrock-admin/snapshots-team2/2026-12.json",
		// dead is not in SetupIDs: leftover folders must not keep the export alive.
		"bedrock-admin/snapshots-dead/2026-12.json",
		"bedrock-admin/usage/dead/role/2026-12.json",
		// team30 must not match team3's prefix check.
		"bedrock-admin/snapshots-team30/2026-12.json",
	}}
	liveIDs := []string{"team1", "team2", "team3", "team4", "team5", "other"}
	got, err := bucketUsers(ctx, liveIDs, l, s, "b-owner", "team1")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"team2", "team3", "team4"}
	if !slices.Equal(got, want) {
		t.Fatalf("bucketUsers = %v, want %v", got, want)
	}

	// Missing bucket (NoSuchBucket) does not fail S3 prefix checks; Lambda reader still found.
	sMissing := fakeS3Lister{err: &smithy.GenericAPIError{Code: "NoSuchBucket", Message: "missing"}}
	got, err = bucketUsers(ctx, liveIDs, l, sMissing, "b-owner", "team1")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"team2"}) {
		t.Fatalf("bucketUsers missing bucket = %v, want [team2]", got)
	}
}

func TestVerifyReaders(t *testing.T) {
	// Delete: unchanged (none -> none) succeeds.
	if err := verifyReaders(nil, nil, []string{"team1"}, false); err != nil {
		t.Fatalf("unchanged delete: %v", err)
	}
	// Delete: a new reader appeared since plan -> abort.
	if err := verifyReaders(nil, []string{"team2"}, []string{"team1", "team2"}, false); err == nil || !strings.Contains(err.Error(), "readers changed since plan") {
		t.Fatalf("new reader before delete: %v", err)
	}
	// Handover: unchanged and target exists -> succeeds.
	if err := verifyReaders([]string{"team2", "team3"}, []string{"team2", "team3"}, []string{"team2", "team3"}, true); err != nil {
		t.Fatalf("unchanged handover: %v", err)
	}
	// Handover: reader list changed since plan -> abort.
	if err := verifyReaders([]string{"team2"}, []string{"team2", "team3"}, []string{"team2", "team3"}, true); err == nil || !strings.Contains(err.Error(), "readers changed since plan") {
		t.Fatalf("changed handover: %v", err)
	}
	// Handover: target no longer exists in liveIDs -> abort.
	if err := verifyReaders([]string{"team2"}, []string{"team2"}, []string{"team3"}, true); err == nil || !strings.Contains(err.Error(), "no longer exists") {
		t.Fatalf("missing handover target: %v", err)
	}
}

type fakeExportGetter struct {
	exp *etypes.Export
}

func (f fakeExportGetter) GetExport(_ context.Context, _ *bcmdataexports.GetExportInput, _ ...func(*bcmdataexports.Options)) (*bcmdataexports.GetExportOutput, error) {
	return &bcmdataexports.GetExportOutput{Export: f.exp}, nil
}

func TestClaimOrphan(t *testing.T) {
	e := &Env{Cfg: &config.Config{ID: "teamb", Region: "us-east-1", CostExport: config.CostExport{SharedWith: "teama", Name: "bedrock-cur-teama", Bucket: "b-teama", Prefix: "cur"}}}
	called := false
	it := &plan.Item{Op: plan.OK, Status: "ok"}
	e.claimOrphan(it, "teama", func(context.Context) error { called = true; return nil })
	if it.Op != plan.Update || len(it.Details) != 1 || !strings.Contains(it.Details[0], "owner teama no longer exists; claim by tagging bedrock-admin:id=teamb") {
		t.Fatalf("claimOrphan item = %+v", it)
	}
	if it.Apply == nil {
		t.Fatal("claimOrphan left Apply nil")
	}
	if err := it.Apply(context.Background()); err != nil || !called {
		t.Fatalf("Apply: err=%v called=%v", err, called)
	}

	want := e.wantExport()
	fg := fakeExportGetter{exp: want}
	// Owner still exists -> Info "shared with teama".
	it = &plan.Item{}
	if err := e.sharedExport(context.Background(), fg, it, "arn:export", "teama", want, []string{"teama", "teamb"}); err != nil {
		t.Fatal(err)
	}
	if it.Op != plan.Info || it.Status != "shared with teama" {
		t.Fatalf("live owner: got %s %q", it.Op, it.Status)
	}
	// Owner no longer exists -> Update to claim.
	it = &plan.Item{}
	if err := e.sharedExport(context.Background(), fg, it, "arn:export", "teama", want, []string{"teamb"}); err != nil {
		t.Fatal(err)
	}
	if it.Op != plan.Update || it.Apply == nil || len(it.Details) != 1 || !strings.Contains(it.Details[0], "owner teama no longer exists") {
		t.Fatalf("orphaned owner: got %+v", it)
	}
	// Destination mismatch stays Conflict even if owner is gone.
	wrong := &etypes.Export{DestinationConfigurations: &etypes.DestinationConfigurations{S3Destination: &etypes.S3Destination{
		S3Bucket: aws.String("other"), S3Prefix: aws.String("cur"), S3Region: aws.String("us-east-1")}}}
	it = &plan.Item{}
	if err := e.sharedExport(context.Background(), fakeExportGetter{exp: wrong}, it, "arn:export", "teama", want, []string{"teamb"}); err != nil {
		t.Fatal(err)
	}
	if it.Op != plan.Conflict || !strings.Contains(it.Status, "writes elsewhere") {
		t.Fatalf("wrong destination: got %s %q", it.Op, it.Status)
	}
}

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
