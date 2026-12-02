package fleet

import (
	"context"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

func TestCheckGroup(t *testing.T) {
	for _, n := range []string{"a", "team-a", "t1", strings.Repeat("a", 40)} {
		if err := CheckGroupName(n); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
	for _, n := range []string{"", "-a", "a-", "Team", "a--b", "a_b", strings.Repeat("a", 41), "x-s3alias", "a/b"} {
		if CheckGroupName(n) == nil {
			t.Errorf("%q accepted", n)
		}
	}
	for _, r := range []string{"arn:aws:iam::111122223333:role/admin", "arn:aws:iam::111122223333:user/ops/jo", "arn:aws:iam::111122223333:root",
		"arn:aws-us-gov:iam::111122223333:role/a"} {
		if err := CheckReader(r); err != nil {
			t.Errorf("%s: %v", r, err)
		}
	}
	for _, r := range []string{"*", "arn:aws:iam::111122223333:role/*", "arn:aws:iam::*:root", "arn:aws:sts::111122223333:assumed-role/a/b",
		"111122223333", "arn:aws:iam::111122223333:group/g"} {
		if CheckReader(r) == nil {
			t.Errorf("%q accepted", r)
		}
	}
	for _, m := range []string{"1111", "111122223333/", "111122223333/A", "111122223333/a/b", "111122223333/a--b", "111122223333/-a"} {
		if _, _, err := ParseMember(m); err == nil {
			t.Errorf("member %q accepted", m)
		}
	}
	acc, id, err := ParseMember("111122223333/rancher-qa")
	if err != nil || acc != "111122223333" || id != "rancherqa" {
		t.Errorf("ParseMember separator: got (%q, %q, %v)", acc, id, err)
	}
	g := Group{Name: "team-a", Members: []string{"111122223333/rancher-qa", "111122223333/rancher_qa"}}
	g.Normalize()
	if !slices.Equal(g.Members, []string{"111122223333/rancherqa"}) {
		t.Errorf("Normalize did not canonicalize/dedupe: %v", g.Members)
	}
	if !g.Contains("111122223333", "rancher-qa") || !g.Contains("111122223333", "rancherqa") {
		t.Errorf("Contains did not match canonical and display spellings")
	}
}

func TestGroupFromAccessPoint(t *testing.T) {
	g, region, acc, err := GroupFromAccessPoint("arn:aws:s3:eu-west-1:999999999999:accesspoint/bedrock-team-a")
	if err != nil || g != "team-a" || region != "eu-west-1" || acc != "999999999999" {
		t.Fatal(g, region, acc, err)
	}
	for _, bad := range []string{"team-a", "arn:aws:s3:eu-west-1:999999999999:accesspoint/other", "arn:aws:s3:::bucket"} {
		if _, _, _, err := GroupFromAccessPoint(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestGroupPatterns(t *testing.T) {
	g := Group{Name: "team-a", Members: []string{"222222222222/mlm1", "111111111111", "111111111111/x", "222222222222/mlm1"},
		Readers: []string{"arn:aws:iam::3:role/b", "arn:aws:iam::3:role/a", "arn:aws:iam::3:role/a"}}
	g.Normalize()
	if !slices.Equal(g.Members, []string{"111111111111", "222222222222/mlm1"}) || !slices.Equal(g.Readers, []string{"arn:aws:iam::3:role/a", "arn:aws:iam::3:role/b"}) {
		t.Fatalf("normalized %+v", g)
	}
	if got := g.ObjectPatterns(); !slices.Equal(got, []string{"111111111111/*", "222222222222/mlm1.json", "222222222222/mlm1/usage/*", "_groups/team-a.json"}) {
		t.Errorf("objects %v", got)
	}
	if got := g.ListPrefixes(); !slices.Equal(got, []string{"111111111111/*", "222222222222/mlm1.json", "222222222222/mlm1/*"}) {
		t.Errorf("list %v", got)
	}
	if sc := g.Scope(); !slices.Equal(sc.Prefixes, []string{"111111111111/"}) || !slices.Equal(sc.Keys, []string{"222222222222/mlm1.json"}) {
		t.Errorf("scope %+v", sc)
	}
	if !g.Contains("111111111111", "any") || !g.Contains("222222222222", "mlm1") || g.Contains("222222222222", "mlm2") {
		t.Error("Contains")
	}
	// Every key the reader reads matches a pattern of the access point policy, and nothing else.
	for key, want := range map[string]bool{"111111111111/a.json": true, "111111111111/a/usage/2026-05.json": true,
		"222222222222/mlm1.json": true, "222222222222/mlm1/usage/2026-05.json": true, "222222222222/mlm2.json": false,
		"_groups/team-a.json": true, "_groups/team-b.json": false} {
		if got := matchesAny(g.ObjectPatterns(), key); got != want {
			t.Errorf("%s: readable %v", key, got)
		}
	}
}

func matchesAny(patterns []string, key string) bool {
	for _, p := range patterns {
		// IAM's * spans slashes, path.Match's doesn't: compare the prefixes of trailing-* patterns.
		if base, ok := strings.CutSuffix(p, "*"); ok && strings.HasPrefix(key, base) {
			return true
		}
		if ok, _ := path.Match(p, key); ok {
			return true
		}
	}
	return false
}

// accessPoint reads a store as a group's reader does: denied outside the group's patterns.
type accessPoint struct {
	store
	g Group
}

func (a accessPoint) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, o ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if !matchesAny(a.g.ListPrefixes(), aws.ToString(in.Prefix)) {
		return nil, &smithy.GenericAPIError{Code: "AccessDenied"}
	}
	return a.store.ListObjectsV2(ctx, in, o...)
}

func (a accessPoint) GetObject(ctx context.Context, in *s3.GetObjectInput, o ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if !matchesAny(a.g.ObjectPatterns(), aws.ToString(in.Key)) {
		return nil, &smithy.GenericAPIError{Code: "AccessDenied"}
	}
	return a.store.GetObject(ctx, in, o...)
}

func TestReadScopeAsGroupReader(t *testing.T) {
	ctx := context.Background()
	s := store{}
	now := time.Date(2026, 5, 20, 7, 0, 0, 0, time.UTC)
	for _, r := range []Report{
		Build(Setup{ID: "a"}, "111111111111", StatusActive, SourceLambda, nil, now),
		Build(Setup{ID: "b"}, "111111111111", StatusActive, SourceLambda, nil, now),
		Build(Setup{ID: "mlm1"}, "222222222222", StatusActive, SourceLambda, nil, now),
		Build(Setup{ID: "mlm2"}, "222222222222", StatusActive, SourceLambda, nil, now),
		Build(Setup{ID: "c"}, "333333333333", StatusActive, SourceLambda, nil, now),
	} {
		if err := Send(ctx, s, "central", r); err != nil {
			t.Fatal(err)
		}
	}
	g := Group{Name: "team-a", Members: []string{"111111111111", "222222222222/mlm1", "222222222222/gone"}}
	if err := PutGroup(ctx, s, "central", g); err != nil {
		t.Fatal(err)
	}
	ap := accessPoint{s, g}
	back, err := ReadGroup(ctx, ap, "central", "team-a")
	if err != nil || !slices.Equal(back.Members, g.Members) {
		t.Fatal(back, err)
	}
	if _, err := ReadGroup(ctx, ap, "central", "team-b"); err == nil {
		t.Fatal("read another group")
	}
	if _, _, err := Read(ctx, ap, "central"); err == nil {
		t.Fatal("a reader listed the whole bucket")
	}
	got, problems, err := ReadScope(ctx, ap, "central", back.Scope())
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, r := range got {
		keys = append(keys, Key(r.Account, r.ID))
	}
	if strings.Join(keys, " ") != "111111111111/a.json 111111111111/b.json 222222222222/mlm1.json" {
		t.Errorf("reports %v", keys)
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "222222222222/gone.json: no report") {
		t.Errorf("problems %v", problems)
	}
	// A prefix the reader may not list is a problem, not a failure.
	_, problems, err = ReadScope(ctx, ap, "central", Scope{Prefixes: []string{"111111111111/", "333333333333/"}})
	if err != nil || len(problems) != 1 || !strings.HasPrefix(problems[0], "333333333333/: can't list") {
		t.Errorf("%v %v", problems, err)
	}
	us, err := ReadUsage(ctx, ap, "central", "2026-05", got)
	if err != nil || len(us) != 0 {
		t.Errorf("usage %v %v", us, err)
	}
}

func TestReadGroups(t *testing.T) {
	ctx := context.Background()
	s := store{}
	for _, g := range []Group{{Name: "b", Members: []string{"111111111111"}}, {Name: "a", Members: []string{"222222222222/x"}}} {
		if err := PutGroup(ctx, s, "central", g); err != nil {
			t.Fatal(err)
		}
	}
	s[GroupKey("bad")] = []byte(`{"name":"bad","members":["nope"]}`)
	s[GroupKey("other")] = []byte(`{"name":"a"}`)
	s["_groups/sub/x.json"] = []byte(`{}`)
	groups, problems, err := ReadGroups(ctx, s, "central")
	if err != nil || len(groups) != 2 || groups[0].Name != "a" || groups[1].Name != "b" {
		t.Fatal(groups, err)
	}
	if len(problems) != 2 {
		t.Errorf("problems %v", problems)
	}
}
