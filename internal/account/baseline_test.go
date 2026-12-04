package account

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/config"
)

func TestGlobalBaselineNote(t *testing.T) {
	for v, warn := range map[string]bool{"": true, "v2.0.0": true, "v2.0.3-4-gabc": true, "v2.1.0": false, "v2.2.0": false, "dev": false} {
		env := map[string]string{}
		if v != "" {
			env[EnvVersion] = v
		}
		got := globalBaselineNote(env)
		if (got != "") != warn {
			t.Errorf("%q: %q", v, got)
		}
		if warn && (!strings.Contains(got, "bedrock claude") || !strings.Contains(got, "bedrock setup --region us-east-1 --yes") ||
			!strings.Contains(got, "list them under models:")) {
			t.Errorf("%q: the warning must say how users fix it: %q", v, got)
		}
	}
}

func TestBaselineNotesGlobalPartnerStillWarns(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Environment":{"Variables":{"` + EnvVersion + `":"v2.0.0"}}}`))
	}))
	defer srv.Close()
	lc := lambda.NewFromConfig(aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("k", "s", ""),
		HTTPClient:  srv.Client(),
	}, func(o *lambda.Options) { o.BaseEndpoint = aws.String(srv.URL) })

	for name, tc := range map[string]struct {
		models   []string
		wantWarn bool
	}{
		"global partner only": {models: []string{"us.anthropic.claude-sonnet-5-5", "global.xai.grok-4.7"}, wantWarn: true},
		"global claude":       {models: []string{"global.anthropic.claude-sonnet-5-5"}, wantWarn: false},
		"empty models":        {models: nil, wantWarn: false},
	} {
		t.Run(name, func(t *testing.T) {
			e := &Env{
				Cfg: &config.Config{ID: "acme", Region: "us-east-1", Models: tc.models},
				C:   &awsx.Clients{Lambda: lc},
			}
			items, err := e.baselineNotes(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			gotWarn := false
			for _, it := range items {
				if it.Target == "global. Claude models" && len(it.Warnings) > 0 {
					gotWarn = true
				}
			}
			if gotWarn != tc.wantWarn {
				t.Errorf("models=%v: gotWarn=%v, want %v (items=%+v)", tc.models, gotWarn, tc.wantWarn, items)
			}
		})
	}
}
