package account

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/lambdacode"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

func TestLambdaTags(t *testing.T) {
	have := map[string]string{policy.IDTag: "acme", "owner": "qe", "pcw_ignore": "0"}
	for name, tc := range map[string]struct {
		want, add map[string]string
		details   []string
	}{
		"nothing wanted": {},
		"already set":    {want: map[string]string{"owner": "qe"}},
		// owner and bedrock-admin:id aren't in want and aren't touched: TagResource only adds.
		"missing and changed": {want: map[string]string{"pcw_ignore": "1", "team": "x"},
			add:     map[string]string{"pcw_ignore": "1", "team": "x"},
			details: []string{`tag pcw_ignore is "0", the file says "1"`, "tag team missing"}},
	} {
		add, d := lambdaTags(have, tc.want)
		if !maps.Equal(add, tc.add) || !slices.Equal(d, tc.details) {
			t.Errorf("%s: %v %q, want %v %q", name, add, d, tc.add, tc.details)
		}
	}
}

func TestKeptTags(t *testing.T) {
	e := &Env{Cfg: &config.Config{ID: "acme", CostExport: config.CostExport{Tags: map[string]string{"pcw_ignore": "1"}}}}
	if got := e.keptTags(); !maps.Equal(got, map[string]string{"pcw_ignore": "1", policy.IDTag: "acme"}) {
		t.Errorf("keptTags: %v", got)
	}
	if e.Cfg.CostExport.Tags[policy.IDTag] != "" {
		t.Error("keptTags changed cost_export.tags")
	}
	e.Cfg.CostExport.Tags = nil
	if got := e.keptTags(); !maps.Equal(got, e.tags()) {
		t.Errorf("no cost_export.tags: %v", got)
	}
}

// fakeLambda serves GetFunction, CreateFunction and TagResource for one function.
type fakeLambda struct {
	mu      sync.Mutex
	exists  bool
	tags    map[string]string
	env     map[string]string
	sha     string
	created map[string]string   // CreateFunction's tags
	tagged  []map[string]string // each TagResource's tags
}

func (f *fakeLambda) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/functions/"):
		if !f.exists {
			w.Header().Set("X-Amzn-Errortype", "ResourceNotFoundException")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"Type":"User","Message":"Function not found"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Configuration": map[string]any{
			"FunctionArn": "arn:aws:lambda:us-west-2:111122223333:function:fn", "CodeSha256": f.sha, "MemorySize": LambdaMemoryMB,
			"State": "Active", "LastUpdateStatus": "Successful", "Environment": map[string]any{"Variables": f.env}}, "Tags": f.tags})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/functions"):
		var in struct{ Tags map[string]string }
		_ = json.Unmarshal(body, &in)
		f.created, f.tags, f.exists = in.Tags, in.Tags, true
		_, _ = io.WriteString(w, `{}`)
	case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/tags/"):
		var in struct{ Tags map[string]string }
		_ = json.Unmarshal(body, &in)
		f.tagged = append(f.tagged, in.Tags)
		maps.Copy(f.tags, in.Tags)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, r.Method+" "+r.URL.Path, http.StatusNotImplemented)
	}
}

func TestFunctionCarriesCostExportTags(t *testing.T) {
	zip, err := lambdacode.Zip()
	if err != nil {
		t.Skip("no Lambda package (make build): ", err)
	}
	f := &fakeLambda{sha: lambdacode.Sha256(zip)}
	srv := httptest.NewServer(f)
	defer srv.Close()
	e := &Env{C: &awsx.Clients{Account: "111122223333", Lambda: lambda.New(lambda.Options{Region: "us-west-2",
		BaseEndpoint: aws.String(srv.URL), Credentials: credentials.NewStaticCredentialsProvider("k", "s", "")})},
		Cfg: &config.Config{ID: "acme", Region: "us-west-2",
			CostExport: config.CostExport{Bucket: "b", Tags: map[string]string{"pcw_ignore": "1"}}}}
	f.env = e.lambdaEnv()
	ctx := context.Background()
	step := func() *plan.Item {
		t.Helper()
		it, err := e.function(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if it.Apply != nil {
			if err := it.Apply(ctx); err != nil {
				t.Fatal(err)
			}
		}
		return it
	}

	// Create: the function gets cost_export.tags along with bedrock-admin:id.
	if it := step(); it.Op != plan.Create || !maps.Equal(f.created, map[string]string{policy.IDTag: "acme", "pcw_ignore": "1"}) {
		t.Fatalf("create: %v, tags %v", it.Op, f.created)
	}
	if it := step(); it.Op != plan.OK || len(f.tagged) != 0 {
		t.Fatalf("re-apply with the tags in place: %v %q, tagged %v", it.Op, it.Details, f.tagged)
	}

	// A function made before the tags (or re-tagged by hand) gets only what's missing or changed,
	// and keeps its other tags.
	f.tags = map[string]string{policy.IDTag: "acme", "owner": "qe", "pcw_ignore": "0"}
	e.Cfg.CostExport.Tags["team"] = "x"
	it := step()
	if it.Op != plan.Update || !slices.Equal(it.Details, []string{`tag pcw_ignore is "0", the file says "1"`, "tag team missing"}) {
		t.Fatalf("missing tags: %v %q", it.Op, it.Details)
	}
	if len(f.tagged) != 1 || !maps.Equal(f.tagged[0], map[string]string{"pcw_ignore": "1", "team": "x"}) {
		t.Fatalf("TagResource: %v", f.tagged)
	}
	if !maps.Equal(f.tags, map[string]string{policy.IDTag: "acme", "owner": "qe", "pcw_ignore": "1", "team": "x"}) {
		t.Fatalf("tags after apply: %v", f.tags)
	}

	// Dropping a tag from the file never removes it from the function.
	delete(e.Cfg.CostExport.Tags, "team")
	if it := step(); it.Op != plan.OK || len(f.tagged) != 1 || f.tags["team"] != "x" {
		t.Fatalf("tag dropped from the file: %v, tagged %v, tags %v", it.Op, f.tagged, f.tags)
	}
}
