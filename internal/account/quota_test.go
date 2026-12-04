package account

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bcmdataexports"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// exportsServer fakes Data Exports with one export per id, all writing to us-east-1.
func exportsServer(t *testing.T, ids []string) *bcmdataexports.Client {
	t.Helper()
	arn := func(id string) string {
		return "arn:aws:bcm-data-exports:us-east-1:111122223333:export/bedrock-cur-" + id
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		var id string
		for _, x := range ids {
			if in["ResourceArn"] == arn(x) || in["ExportArn"] == arn(x) {
				id = x
			}
		}
		switch strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "AWSBillingAndCostManagementDataExports.") {
		case "ListExports":
			var refs []map[string]string
			for _, x := range ids {
				refs = append(refs, map[string]string{"ExportArn": arn(x), "ExportName": "bedrock-cur-" + x})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Exports": refs})
		case "ListTagsForResource":
			_, _ = fmt.Fprintf(w, `{"ResourceTags":[{"Key":%q,"Value":%q}]}`, policy.IDTag, id)
		case "GetExport":
			_, _ = fmt.Fprintf(w, `{"Export":{"Name":"bedrock-cur-%s","DataQuery":{"QueryStatement":"SELECT 1"},`+
				`"DestinationConfigurations":{"S3Destination":{"S3Bucket":"b-%s","S3Prefix":"cur","S3Region":"us-east-1",`+
				`"S3OutputConfigurations":{"OutputType":"CUSTOM","Format":"PARQUET","Compression":"PARQUET","Overwrite":"OVERWRITE_REPORT"}}},`+
				`"RefreshCadence":{"Frequency":"SYNCHRONOUS"}}}`, id, id)
		default:
			t.Errorf("unexpected request %s", r.Header.Get("X-Amz-Target"))
			http.Error(w, "unhandled", http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return bcmdataexports.NewFromConfig(aws.Config{Region: "us-east-1", HTTPClient: srv.Client(),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
		func(o *bcmdataexports.Options) { o.BaseEndpoint = aws.String(srv.URL) })
}

func TestExportQuotaFull(t *testing.T) {
	live := func() ([]string, error) { return []string{"team1", "team2", "team3", "team4", "team5", "team6"}, nil }
	for _, tc := range []struct {
		name string
		ids  []string
		full bool
	}{
		{"room for one more", []string{"team1", "team2", "team3", "team4"}, false},
		{"quota reached", []string{"team1", "team2", "team3", "team4", "team5"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &Env{C: &awsx.Clients{Exports: exportsServer(t, tc.ids)}, Cfg: &config.Config{ID: "team6", Region: "us-east-1"}}
			it := &plan.Item{Op: plan.OK}
			full, err := e.exportQuotaFull(context.Background(), it, live)
			if err != nil {
				t.Fatal(err)
			}
			if full != tc.full {
				t.Fatalf("full = %v, want %v", full, tc.full)
			}
			if !full {
				if it.Op != plan.OK {
					t.Fatalf("item changed: %+v", it)
				}
				return
			}
			if it.Op != plan.Conflict || !strings.Contains(it.Status, "set cost_export.shared_with: team1 in the file") ||
				!strings.Contains(it.Status, "team1 (us-east-1), team2 (us-east-1), team3 (us-east-1), team4 (us-east-1), team5 (us-east-1)") {
				t.Fatalf("got %s %q", it.Op, it.Status)
			}
		})
	}
}
