package account

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bcmdataexports"
	etypes "github.com/aws/aws-sdk-go-v2/service/bcmdataexports/types"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// BucketUsers returns the other setups in the account, sorted, whose monthly Lambda reads the cost
// export in bucket.
func BucketUsers(ctx context.Context, c *awsx.Clients, bucket, except string) ([]string, error) {
	ids, err := SetupIDs(ctx, c.IAM)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, id := range ids {
		if id == except {
			continue
		}
		d, ok, err := DeployedExport(ctx, c.Lambda, id)
		if err != nil {
			return nil, err
		}
		if ok && strings.EqualFold(d.Bucket, bucket) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out, nil
}

// sharing reports whether this setup reads another setup's cost export.
func (e *Env) sharing() bool { return e.Cfg.CostExport.SharedWith != "" }

// shared marks the item of a cost export or bucket this setup reads but doesn't own (tagged id):
// info when another setup made it, else a conflict.
func (e *Env) shared(it *plan.Item, exists bool, id string) {
	owner := e.Cfg.CostExport.SharedWith
	switch {
	case !exists:
		it.Op, it.Status = plan.Conflict, fmt.Sprintf("missing; cost_export.shared_with is %s, so apply id %s first", owner, owner)
	case id == "":
		it.Op, it.Status = plan.Conflict, "exists without a "+policy.IDTag+" tag (made outside bedrock-admin); shared_with needs one made by id "+owner
	default:
		it.Op, it.Status = plan.Info, "shared with "+id
	}
}

// newSetupOnly is a conflict when this id already has its own cost export or its Lambda reads
// another bucket: sharing is for new setups, and existing ones move to a new id instead.
func (e *Env) newSetupOnly(ctx context.Context, it *plan.Item) (bool, error) {
	own := policy.ExportName(e.Cfg.ID)
	if own != e.Cfg.CostExport.Name {
		arn, err := FindExport(ctx, e.C.Exports, own)
		if err != nil {
			return false, err
		}
		if arn != "" {
			it.Op, it.Status = plan.Conflict, fmt.Sprintf("id %s already has its own cost export %s; sharing is for new setups "+
				"(set up a new id with shared_with, then bedrock-admin move --from %s)", e.Cfg.ID, own, e.Cfg.ID)
			return false, nil
		}
	}
	d, ok, err := DeployedExport(ctx, e.C.Lambda, e.Cfg.ID)
	if err != nil {
		return false, err
	}
	if ok && !strings.EqualFold(d.Bucket, e.Cfg.CostExport.Bucket) {
		it.Op, it.Status = plan.Conflict, fmt.Sprintf("id %s already reads its cost export from s3://%s; sharing is for new setups "+
			"(set up a new id with shared_with, then bedrock-admin move --from %s)", e.Cfg.ID, d.Bucket, e.Cfg.ID)
		return false, nil
	}
	return true, nil
}

// sharedExport checks an export another setup owns: it must write where cost_export says.
func (e *Env) sharedExport(ctx context.Context, it *plan.Item, arn, id string, want *etypes.Export) error {
	if id == "" {
		e.shared(it, true, id)
		return nil
	}
	got, err := e.C.Exports.GetExport(ctx, &bcmdataexports.GetExportInput{ExportArn: aws.String(arn)})
	if err != nil {
		return fmt.Errorf("reading cost export %s: %w", e.Cfg.CostExport.Name, err)
	}
	if d := destinationDiff(got.Export, want); len(d) > 0 {
		it.Op, it.Status = plan.Conflict, "writes elsewhere than cost_export says ("+strings.Join(d, ", ")+")"
		return nil
	}
	e.shared(it, true, id)
	return nil
}

// guardShared keeps an owner from moving or renaming an export other setups read: users are the
// setups that read the export's bucket.
func guardShared(it *plan.Item, users []string, change string) {
	if len(users) == 0 {
		return
	}
	if it.Op == plan.OK {
		it.Status = "ok (shared with " + strings.Join(users, ", ") + ")"
		return
	}
	if it.Op == plan.Create || it.Op == plan.Update && change != "" {
		it.Op, it.Apply = plan.Conflict, nil
		it.Status = fmt.Sprintf("ids %s read this cost export (cost_export.shared_with); %s would break them, so keep cost_export as it was",
			strings.Join(users, ", "), change)
		return
	}
	it.Notes = append(it.Notes, "shared with "+strings.Join(users, ", "))
}

// destinationDiff lists how the export's S3 destination differs from want's.
func destinationDiff(got, want *etypes.Export) []string {
	if got == nil || got.DestinationConfigurations == nil || got.DestinationConfigurations.S3Destination == nil {
		return []string{"destination missing"}
	}
	g, w := got.DestinationConfigurations.S3Destination, want.DestinationConfigurations.S3Destination
	var d []string
	for _, f := range []struct{ name, got, want string }{
		{"bucket", aws.ToString(g.S3Bucket), aws.ToString(w.S3Bucket)},
		{"prefix", aws.ToString(g.S3Prefix), aws.ToString(w.S3Prefix)},
		{"bucket region", aws.ToString(g.S3Region), aws.ToString(w.S3Region)},
	} {
		if f.got != f.want {
			d = append(d, fmt.Sprintf("%s %s → %s", f.name, f.got, f.want))
		}
	}
	return d
}
