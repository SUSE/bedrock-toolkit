package fleetcli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/s3control"
	s3ctypes "github.com/aws/aws-sdk-go-v2/service/s3control/types"
	"github.com/aws/smithy-go"

	"github.com/SUSE/bedrock-toolkit/internal/cliapp"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// fakeS3 is a bucket in memory.
type fakeS3 map[string][]byte

func (s fakeS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	b, _ := io.ReadAll(in.Body)
	s[aws.ToString(in.Key)] = b
	return &s3.PutObjectOutput{}, nil
}

func (s fakeS3) DeleteObject(_ context.Context, in *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	delete(s, aws.ToString(in.Key))
	return &s3.DeleteObjectOutput{}, nil
}

func (s fakeS3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	out := &s3.ListObjectsV2Output{IsTruncated: aws.Bool(false)}
	for k := range s {
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) {
			out.Contents = append(out.Contents, s3types.Object{Key: aws.String(k)})
		}
	}
	return out, nil
}

func (s fakeS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	b, ok := s[aws.ToString(in.Key)]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "NoSuchKey"}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(b))}, nil
}

// fakeAPs are the account's access points: name to bucket and policy.
type fakeAPs map[string]*fakeAP

type fakeAP struct{ bucket, policy string }

func notFound(code string) error { return &smithy.GenericAPIError{Code: code} }

func (f fakeAPs) GetAccessPoint(_ context.Context, in *s3control.GetAccessPointInput, _ ...func(*s3control.Options)) (*s3control.GetAccessPointOutput, error) {
	ap := f[aws.ToString(in.Name)]
	if ap == nil {
		return nil, notFound("NoSuchAccessPoint")
	}
	return &s3control.GetAccessPointOutput{Bucket: aws.String(ap.bucket), Name: in.Name}, nil
}

func (f fakeAPs) CreateAccessPoint(_ context.Context, in *s3control.CreateAccessPointInput, _ ...func(*s3control.Options)) (*s3control.CreateAccessPointOutput, error) {
	if c := in.PublicAccessBlockConfiguration; c == nil || !aws.ToBool(c.BlockPublicPolicy) || !aws.ToBool(c.RestrictPublicBuckets) {
		return nil, notFound("public")
	}
	f[aws.ToString(in.Name)] = &fakeAP{bucket: aws.ToString(in.Bucket)}
	return &s3control.CreateAccessPointOutput{}, nil
}

func (f fakeAPs) DeleteAccessPoint(_ context.Context, in *s3control.DeleteAccessPointInput, _ ...func(*s3control.Options)) (*s3control.DeleteAccessPointOutput, error) {
	delete(f, aws.ToString(in.Name))
	return &s3control.DeleteAccessPointOutput{}, nil
}

func (f fakeAPs) GetAccessPointPolicy(_ context.Context, in *s3control.GetAccessPointPolicyInput, _ ...func(*s3control.Options)) (*s3control.GetAccessPointPolicyOutput, error) {
	ap := f[aws.ToString(in.Name)]
	if ap == nil || ap.policy == "" {
		return nil, notFound("NoSuchAccessPointPolicy")
	}
	return &s3control.GetAccessPointPolicyOutput{Policy: aws.String(ap.policy)}, nil
}

func (f fakeAPs) PutAccessPointPolicy(_ context.Context, in *s3control.PutAccessPointPolicyInput, _ ...func(*s3control.Options)) (*s3control.PutAccessPointPolicyOutput, error) {
	f[aws.ToString(in.Name)].policy = aws.ToString(in.Policy)
	return &s3control.PutAccessPointPolicyOutput{}, nil
}

func (f fakeAPs) DeleteAccessPointPolicy(_ context.Context, in *s3control.DeleteAccessPointPolicyInput, _ ...func(*s3control.Options)) (*s3control.DeleteAccessPointPolicyOutput, error) {
	f[aws.ToString(in.Name)].policy = ""
	return &s3control.DeleteAccessPointPolicyOutput{}, nil
}

func (f fakeAPs) ListAccessPoints(_ context.Context, in *s3control.ListAccessPointsInput, _ ...func(*s3control.Options)) (*s3control.ListAccessPointsOutput, error) {
	out := &s3control.ListAccessPointsOutput{}
	for n, ap := range f {
		if ap.bucket == aws.ToString(in.Bucket) {
			out.AccessPointList = append(out.AccessPointList, s3ctypes.AccessPoint{Name: aws.String(n), Bucket: aws.String(ap.bucket)})
		}
	}
	return out, nil
}

func applyAll(t *testing.T, items []*plan.Item) {
	t.Helper()
	for _, it := range items {
		if it.Apply != nil {
			if err := it.Apply(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func ops(items []*plan.Item) string {
	var s []string
	for _, it := range items {
		s = append(s, string(it.Op)+" "+it.Target)
	}
	return strings.Join(s, "; ")
}

const owner = "999999999999"

func testGroup() fleet.Group {
	g := fleet.Group{Schema: 1, Name: "team-a", Members: []string{"111111111111"}, Readers: []string{"arn:aws:iam::444455556666:role/team-a-admin"},
		AccessPoint: policy.AccessPointARN("eu-west-1", owner, "bedrock-team-a")}
	g.Normalize()
	return g
}

func TestGroupItems(t *testing.T) {
	ctx := context.Background()
	s3c, aps := fakeS3{}, fakeAPs{}
	now := func() time.Time { return time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC) }
	want := testGroup()
	items, err := groupItems(ctx, aps, s3c, owner, "central", "team-a", nil, &want, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := ops(items); got != "create group file s3://central/_groups/team-a.json; create access point bedrock-team-a; create policy of bedrock-team-a" {
		t.Fatal(got)
	}
	applyAll(t, items)
	if aps["bedrock-team-a"].bucket != "central" || !strings.Contains(aps["bedrock-team-a"].policy, "/object/111111111111/*") {
		t.Fatalf("access point %+v", aps["bedrock-team-a"])
	}
	back, err := fleet.ReadGroup(ctx, s3c, "central", "team-a")
	if err != nil || back.UpdatedAt.IsZero() || back.AccessPoint != want.AccessPoint {
		t.Fatal(back, err)
	}

	// Nothing to do once applied.
	items, _ = groupItems(ctx, aps, s3c, owner, "central", "team-a", &back, &want, now)
	if plan := (&plan.Plan{Items: items}); plan.Changes() != 0 {
		t.Fatalf("not idempotent: %s", ops(items))
	}

	// A new member updates the file and the policy; dropping the readers leaves only the denials.
	more := want
	more.Members = append(more.Members, "222222222222/mlm1")
	items, _ = groupItems(ctx, aps, s3c, owner, "central", "team-a", &back, &more, now)
	if got := ops(items); got != "update group file s3://central/_groups/team-a.json; ok access point bedrock-team-a; update policy of bedrock-team-a" ||
		items[0].Details[0] != "members: add 222222222222/mlm1" {
		t.Fatal(got, items[0].Details)
	}
	none := want
	none.Readers = nil
	items, _ = groupItems(ctx, aps, s3c, owner, "central", "team-a", &back, &none, now)
	if got := ops(items); !strings.Contains(got, "update policy of bedrock-team-a") {
		t.Fatal(got)
	}
	applyAll(t, items)
	if p := aps["bedrock-team-a"].policy; strings.Contains(p, "Allow") || !strings.Contains(p, "DenyReadsOutsideTheGroup") {
		t.Fatalf("without readers the policy keeps only its denials:\n%s", p)
	}

	// Removing the group deletes the access point first, then the file.
	items, _ = groupItems(ctx, aps, s3c, owner, "central", "team-a", &back, nil, now)
	if got := ops(items); got != "delete access point bedrock-team-a; delete group file s3://central/_groups/team-a.json" {
		t.Fatal(got)
	}
	applyAll(t, items)
	if len(aps) != 0 || len(s3c) != 0 {
		t.Fatalf("left %v %v", aps, s3c)
	}

	// An access point of the name on another bucket is a conflict, not taken over.
	aps["bedrock-team-a"] = &fakeAP{bucket: "other"}
	if _, err := groupItems(ctx, aps, s3c, owner, "central", "team-a", nil, &want, now); err == nil || !strings.Contains(err.Error(), "on bucket other") {
		t.Fatal(err)
	}
}

func TestReconcileGroups(t *testing.T) {
	ctx := context.Background()
	s3c, aps := fakeS3{}, fakeAPs{}
	now := time.Now
	g := testGroup()
	if err := fleet.PutGroup(ctx, s3c, "central", g); err != nil {
		t.Fatal(err)
	}
	s3c[fleet.GroupKey("broken")] = []byte("not json")
	aps["bedrock-broken"] = &fakeAP{bucket: "central", policy: "keep"}
	aps["bedrock-gone"] = &fakeAP{bucket: "central"}
	aps["bedrock-elsewhere"] = &fakeAP{bucket: "other"}
	aps["mine"] = &fakeAP{bucket: "central"}
	items, problems, err := reconcileGroups(ctx, aps, s3c, owner, "eu-west-1", "central", now)
	if err != nil {
		t.Fatal(err)
	}
	got := ops(items)
	for _, want := range []string{"create access point bedrock-team-a", "create policy of bedrock-team-a", "delete access point bedrock-gone"} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q: %s", want, got)
		}
	}
	if strings.Contains(got, "broken") || strings.Contains(got, "elsewhere") || strings.Contains(got, "mine") || len(problems) != 1 {
		t.Errorf("touched what isn't its own: %s %v", got, problems)
	}
	applyAll(t, items)
	items, _, _ = reconcileGroups(ctx, aps, s3c, owner, "eu-west-1", "central", now)
	if (&plan.Plan{Items: items}).Changes() != 0 {
		t.Errorf("not idempotent: %s", ops(items))
	}
	// Drift: a policy changed by hand is put back.
	aps["bedrock-team-a"].policy = `{"Version":"2012-10-17","Statement":[]}`
	items, _, _ = reconcileGroups(ctx, aps, s3c, owner, "eu-west-1", "central", now)
	if got := ops(items); !strings.Contains(got, "update policy of bedrock-team-a") {
		t.Error(got)
	}
}

func TestHasStatement(t *testing.T) {
	if !hasStatement(policy.ReportBucketPolicy("b", owner, "o-abcdefghij", nil), policy.DelegateToAccessPointsSid) {
		t.Error("fleet init's policy delegates")
	}
	if hasStatement(`{"Statement":[{"Sid":"Other"}]}`, policy.DelegateToAccessPointsSid) || hasStatement("x", "y") {
		t.Error("no statement")
	}
}

func TestSavedGroups(t *testing.T) {
	a := &App{Base: &cliapp.Base{}, GroupsFile: filepath.Join(t.TempDir(), "cfg", "fleet-groups.json")}
	s, err := a.loadSavedGroups()
	if err != nil || len(s.Groups) != 0 {
		t.Fatal(s, err)
	}
	s.put(savedGroup{Name: "team-b", AccessPoint: "arn:b"})
	s.put(savedGroup{Name: "team-a", AccessPoint: "arn:a"})
	s.put(savedGroup{Name: "team-b", AccessPoint: "arn:b2"})
	if err := a.saveSavedGroups(s); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(a.GroupsFile)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatal(fi, err)
	}
	back, err := a.loadSavedGroups()
	if err != nil || back.Default != "team-b" || len(back.Groups) != 2 || back.Groups[0].Name != "team-a" || back.Groups[1].AccessPoint != "arn:b2" {
		t.Fatalf("%+v %v", back, err)
	}
	if g, ok := back.find("arn:a"); !ok || g.Name != "team-a" {
		t.Error("find by ARN")
	}
	if names := a.savedGroupNames(); strings.Join(names, ",") != "team-a,team-b" {
		t.Error(names)
	}
}

func TestWriteFleetByGroup(t *testing.T) {
	now := time.Date(2026, 5, 20, 9, 0, 0, 0, time.UTC)
	g := testGroup()
	g.Members = append(g.Members, "222222222222/mlm1")
	reports := []fleet.Report{
		{Account: "111111111111", ID: "a", Status: fleet.StatusActive, Month: "2026-05", SpendUSD: 10, Users: fleet.Counts{Onboarded: 3}},
		{Account: "111111111111", ID: "old", Status: fleet.StatusUninstalled, Month: "2026-05", SpendUSD: 50, Users: fleet.Counts{Onboarded: 9}},
		{Account: "222222222222", ID: "mlm1", Status: fleet.StatusActive, Month: "2026-04", SpendUSD: 7, Users: fleet.Counts{Onboarded: 2}},
		{Account: "222222222222", ID: "mlm2", Status: fleet.StatusActive, Month: "2026-05", SpendUSD: 100, Users: fleet.Counts{Onboarded: 4}},
	}
	row := fleet.SummarizeGroup(g, reports, nil, "2026-05")
	if row.Setups != 2 || row.Onboarded != 5 || row.SpendUSD != 10 || row.Active != nil {
		t.Fatalf("%+v", row)
	}
	var out bytes.Buffer
	a := &App{Base: &cliapp.Base{Out: &out}}
	if err := writeFleetByGroup(a, []FleetGroupRowJSON{row, {Group: "team-b", Members: []string{"3"}, Setups: 1, SpendUSD: 20}}, now); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if !strings.Contains(s, "GROUP   MEMBERS  SETUPS  ONBOARDED  ACTIVE  SPEND (USD)") || strings.Index(s, "team-b") > strings.Index(s, "team-a") {
		t.Errorf("by spend:\n%s", s)
	}
	out.Reset()
	a.fleetFormat = "csv"
	_ = writeFleetByGroup(a, []FleetGroupRowJSON{row}, now)
	if !strings.HasPrefix(out.String(), "GROUP,MEMBERS,SETUPS,ONBOARDED,ACTIVE,SPEND (USD)\nteam-a,2,2,5,,") {
		t.Errorf("csv:\n%s", out.String())
	}
	b, _ := json.Marshal(row)
	if strings.Contains(string(b), "active") {
		t.Errorf("no active without usage: %s", b)
	}
}

func TestFleetGroupFlags(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"group", "add", "Team"}, "group name"},
		{[]string{"group", "add", "team-a"}, "--member"},
		{[]string{"group", "add", "team-a", "--member", "1"}, "12-digit"},
		{[]string{"group", "add", "team-a", "--reader", "arn:aws:iam::111122223333:role/*"}, "reader"},
		{[]string{"group", "use", "team-z"}, "isn't saved"},
		{[]string{"report", "--by", "group", "--group", "team-a"}, "--group"},
		{[]string{"report", "--by", "group", "--product", "x"}, "--product"},
		{[]string{"report", "--group", "Team"}, "group name"},
	} {
		t.Setenv("HOME", t.TempDir())
		if code, _, errs := run(t, c.args...); code == 0 || !strings.Contains(errs, c.want) {
			t.Errorf("%v: %d %s", c.args, code, errs)
		}
	}
}

// newRoleAPs rejects the policy as IAM does for a reader it hasn't seen yet.
type newRoleAPs struct{ fakeAPs }

func (newRoleAPs) PutAccessPointPolicy(context.Context, *s3control.PutAccessPointPolicyInput, ...func(*s3control.Options)) (*s3control.PutAccessPointPolicyOutput, error) {
	return nil, &smithy.GenericAPIError{Code: "MalformedPolicy", Message: "Invalid principal in policy"}
}

func TestGroupItemsInvalidPrincipal(t *testing.T) {
	ctx := context.Background()
	now := func() time.Time { return time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC) }
	want := testGroup()
	items, err := groupItems(ctx, newRoleAPs{fakeAPs{}}, fakeS3{}, owner, "central", "team-a", nil, &want, now)
	if err != nil {
		t.Fatal(err)
	}
	var last error
	for _, it := range items {
		if it.Apply != nil {
			if last = it.Apply(ctx); last != nil {
				break
			}
		}
	}
	if last == nil || !strings.Contains(last.Error(), "IAM hasn't seen it yet") {
		t.Fatal(last)
	}
}
