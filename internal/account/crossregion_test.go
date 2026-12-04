package account

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// usEast1Bucket fakes S3 for one bucket in us-east-1 tagged with owner's id.
func usEast1Bucket(t *testing.T, owner string) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case r.URL.Query().Has("location"):
			_, _ = w.Write([]byte(`<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></LocationConstraint>`))
		case r.URL.Query().Has("tagging"):
			_, _ = w.Write([]byte(`<Tagging><TagSet><Tag><Key>` + policy.IDTag + `</Key><Value>` + owner + `</Value></Tag></TagSet></Tagging>`))
		default:
			t.Errorf("unexpected S3 request %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			http.Error(w, "unhandled", http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("k", "s", "")})
}

func TestBucketInAnotherRegion(t *testing.T) {
	live := func() ([]string, error) { return []string{"team1", "team6"}, nil }
	// The clients' region is the bucket's, so S3In hands back the fake for it.
	clients := func() *awsx.Clients {
		return &awsx.Clients{Account: "111122223333", Region: "us-east-1", S3: usEast1Bucket(t, "team1")}
	}

	reader := &Env{C: clients(), Cfg: &config.Config{ID: "team6", Region: "eu-central-1",
		CostExport: config.CostExport{SharedWith: "team1", Bucket: "bedrock-cur-111122223333-team1"}}}
	it, err := reader.bucket(context.Background(), live)
	if err != nil {
		t.Fatal(err)
	}
	if it.Op != plan.Info || it.Status != "shared with team1" {
		t.Fatalf("reader in eu-central-1: got %s %q", it.Op, it.Status)
	}
	if reader.bucketRegion != "us-east-1" {
		t.Fatalf("bucketRegion = %q, want us-east-1", reader.bucketRegion)
	}
	if got := reader.lambdaEnv()[EnvSnapshotRegion]; got != "us-east-1" {
		t.Fatalf("Lambda %s = %q, want us-east-1", EnvSnapshotRegion, got)
	}

	owner := &Env{C: clients(), Cfg: &config.Config{ID: "team1", Region: "eu-central-1",
		CostExport: config.CostExport{Bucket: "bedrock-cur-111122223333-team1"}}}
	it, err = owner.bucket(context.Background(), live)
	if err != nil {
		t.Fatal(err)
	}
	if it.Op != plan.Conflict || !strings.Contains(it.Status, "exists in us-east-1, but region is eu-central-1") {
		t.Fatalf("owner: got %s %q", it.Op, it.Status)
	}
}

func TestSnapshotRegionOnlyAcrossRegions(t *testing.T) {
	cfg := &config.Config{ID: "team6", Region: "us-east-1", CostExport: config.CostExport{SharedWith: "team1", Bucket: "b"}}
	for _, region := range []string{"", "us-east-1"} {
		e := &Env{C: &awsx.Clients{Account: "111122223333"}, Cfg: cfg, bucketRegion: region}
		if v, ok := e.lambdaEnv()[EnvSnapshotRegion]; ok {
			t.Fatalf("bucket region %q: %s = %q, want unset", region, EnvSnapshotRegion, v)
		}
	}
}
