package account

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bcmdataexports"
	etypes "github.com/aws/aws-sdk-go-v2/service/bcmdataexports/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

type lambdaReader interface {
	GetFunctionConfiguration(context.Context, *lambda.GetFunctionConfigurationInput, ...func(*lambda.Options)) (*lambda.GetFunctionConfigurationOutput, error)
}

type s3Lister interface {
	ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
}

type s3MarkerClient interface {
	HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	DeleteObject(context.Context, *s3.DeleteObjectInput, ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
}

type readerMarker struct {
	ID         string `json:"id"`
	SharedWith string `json:"shared_with"`
	At         string `json:"at"`
}

// BucketUsers returns the other setups in the account, sorted, that read the cost export in bucket:
// any live setup in SetupIDs with a reader marker (bedrock-admin/readers/<id>), whose deployed
// monthly Lambda points at bucket, or that has files under bedrock-admin/snapshots-<id>/ or
// bedrock-admin/usage/<id>/ in bucket.
func BucketUsers(ctx context.Context, c *awsx.Clients, bucket, except string) ([]string, error) {
	ids, err := SetupIDs(ctx, c.IAM)
	if err != nil {
		return nil, err
	}
	return bucketUsersWithIDs(ctx, c, ids, bucket, except)
}

func bucketUsersWithIDs(ctx context.Context, c *awsx.Clients, ids []string, bucket, except string) ([]string, error) {
	var s3c s3Lister
	if c.S3 != nil && bucket != "" {
		region, exists, err := c.BucketRegion(ctx, bucket)
		if err != nil {
			return nil, fmt.Errorf("checking bucket %s: %w", bucket, err)
		}
		if exists {
			s3c = c.S3In(region)
		}
	}
	return bucketUsers(ctx, ids, c.Lambda, s3c, bucket, except)
}

func bucketUsers(ctx context.Context, ids []string, l lambdaReader, s3c s3Lister, bucket, except string) ([]string, error) {
	markers, err := readerMarkers(ctx, s3c, bucket)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, id := range ids {
		if id == except {
			continue
		}
		if markers[id] {
			out = append(out, id)
			continue
		}
		if l != nil {
			d, ok, err := DeployedExport(ctx, l, id)
			if err != nil {
				return nil, err
			}
			if ok && strings.EqualFold(d.Bucket, bucket) {
				out = append(out, id)
				continue
			}
		}
		found := false
		for _, prefix := range []string{
			config.DefaultSnapshotPrefix + "-" + id + "/",
			policy.UsageFilesPrefix + id + "/",
		} {
			ok, err := hasPrefix(ctx, s3c, bucket, prefix)
			if err != nil {
				return nil, err
			}
			if ok {
				found = true
				break
			}
		}
		if found {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out, nil
}

func readerMarkers(ctx context.Context, c s3Lister, bucket string) (map[string]bool, error) {
	out := map[string]bool{}
	if c == nil || bucket == "" {
		return out, nil
	}
	var token *string
	for {
		r, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            aws.String(bucket),
			Prefix:            aws.String(policy.ReaderMarkersPrefix),
			ContinuationToken: token,
		})
		if awsx.IsNotFound(err) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("listing s3://%s/%s: %w", bucket, policy.ReaderMarkersPrefix, err)
		}
		for _, obj := range r.Contents {
			if id, ok := strings.CutPrefix(aws.ToString(obj.Key), policy.ReaderMarkersPrefix); ok && id != "" && !strings.Contains(id, "/") {
				out[id] = true
			}
		}
		if !aws.ToBool(r.IsTruncated) || r.NextContinuationToken == nil {
			return out, nil
		}
		token = r.NextContinuationToken
	}
}

func hasReaderMarker(ctx context.Context, c s3MarkerClient, bucket, id string) (bool, error) {
	if c == nil || bucket == "" {
		return false, nil
	}
	_, err := c.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(policy.ReaderMarkerKey(id)),
	})
	if awsx.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking s3://%s/%s: %w", bucket, policy.ReaderMarkerKey(id), err)
	}
	return true, nil
}

func putReaderMarker(ctx context.Context, c s3MarkerClient, bucket, id, sharedWith string, now time.Time) error {
	body, err := json.Marshal(readerMarker{ID: id, SharedWith: sharedWith, At: now.UTC().Format(time.RFC3339)})
	if err != nil {
		return err
	}
	_, err = c.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(bucket),
		Key:         aws.String(policy.ReaderMarkerKey(id)),
		Body:        bytes.NewReader(body),
		ContentType: aws.String("application/json"),
	})
	if err != nil {
		return fmt.Errorf("writing s3://%s/%s: %w", bucket, policy.ReaderMarkerKey(id), err)
	}
	return nil
}

func deleteReaderMarker(ctx context.Context, c s3MarkerClient, bucket, id string) error {
	_, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(policy.ReaderMarkerKey(id)),
	})
	if awsx.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("deleting s3://%s/%s: %w", bucket, policy.ReaderMarkerKey(id), err)
	}
	return nil
}

func (e *Env) readerMarkerItem(ctx context.Context, c s3MarkerClient, bucket string) (*plan.Item, error) {
	key := policy.ReaderMarkerKey(e.Cfg.ID)
	it := e.item("1.1", "cost export reader marker s3://"+bucket+"/"+key)
	exists, err := hasReaderMarker(ctx, c, bucket, e.Cfg.ID)
	if err != nil {
		return nil, err
	}
	if exists {
		return it, nil
	}
	it.Op = plan.Create
	it.Details = []string{"register as a reader of the shared cost export"}
	it.Apply = func(ctx context.Context) error {
		return putReaderMarker(ctx, c, bucket, e.Cfg.ID, e.Cfg.CostExport.SharedWith, time.Now())
	}
	return it, nil
}

func hasPrefix(ctx context.Context, c s3Lister, bucket, prefix string) (bool, error) {
	if c == nil || bucket == "" {
		return false, nil
	}
	r, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket:  aws.String(bucket),
		Prefix:  aws.String(prefix),
		MaxKeys: aws.Int32(1),
	})
	if awsx.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("listing s3://%s/%s: %w", bucket, prefix, err)
	}
	return len(r.Contents) > 0, nil
}

// ExportReaders returns, for each setup id in ids that owns a cost export, the sorted list of
// other live setups in ids reading that export's bucket.
func ExportReaders(ctx context.Context, c *awsx.Clients, ids []string) (map[string][]string, error) {
	out := map[string][]string{}
	if c.Exports == nil || len(ids) < 2 {
		return out, nil
	}
	p := bcmdataexports.NewListExportsPaginator(c.Exports, &bcmdataexports.ListExportsInput{})
	for p.HasMorePages() {
		r, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing cost exports: %w", err)
		}
		for _, x := range r.Exports {
			arn := aws.ToString(x.ExportArn)
			owner, err := ExportID(ctx, c.Exports, arn)
			if err != nil {
				return nil, err
			}
			if owner == "" || !slices.Contains(ids, owner) {
				continue
			}
			got, err := c.Exports.GetExport(ctx, &bcmdataexports.GetExportInput{ExportArn: aws.String(arn)})
			if err != nil {
				return nil, fmt.Errorf("reading cost export %s: %w", aws.ToString(x.ExportName), err)
			}
			if got.Export == nil || got.Export.DestinationConfigurations == nil || got.Export.DestinationConfigurations.S3Destination == nil {
				continue
			}
			bucket := aws.ToString(got.Export.DestinationConfigurations.S3Destination.S3Bucket)
			readers, err := bucketUsersWithIDs(ctx, c, ids, bucket, owner)
			if err != nil {
				return nil, err
			}
			if len(readers) > 0 {
				out[owner] = mergeSorted(out[owner], readers)
			}
		}
	}
	return out, nil
}

func mergeSorted(a, b []string) []string {
	merged := append(slices.Clone(a), b...)
	slices.Sort(merged)
	return slices.Compact(merged)
}

// verifyReaders re-checks readers at apply time against planned. It aborts when the readers list
// changed since plan, or when handing over to a reader that no longer exists in liveIDs.
func verifyReaders(planned, current, liveIDs []string, handOver bool) error {
	if !slices.Equal(current, planned) {
		return fmt.Errorf("readers changed since plan (was %s, now %s); re-run", joinReaders(planned), joinReaders(current))
	}
	if handOver && (len(planned) == 0 || !slices.Contains(liveIDs, planned[0])) {
		target := ""
		if len(planned) > 0 {
			target = planned[0]
		}
		return fmt.Errorf("handover target %q no longer exists; re-run", target)
	}
	return nil
}

func joinReaders(ids []string) string {
	if len(ids) == 0 {
		return "none"
	}
	return strings.Join(ids, ", ")
}

// claimOrphan marks an existing shared resource whose tagged owner no longer exists as an update
// that retags it to this reader.
func (e *Env) claimOrphan(it *plan.Item, owner string, apply func(context.Context) error) {
	it.Op, it.Status, it.Apply = plan.Update, "", apply
	it.Details = []string{fmt.Sprintf("owner %s no longer exists; claim by tagging %s=%s", owner, policy.IDTag, e.Cfg.ID)}
}

// markHandedOver labels an owned bucket or export whose config still sets shared_with: <from>
// (after handover or orphan claim) so plan shows ownership clearly instead of generic "ok".
func markHandedOver(it *plan.Item, from string, readers []string) {
	if from == "" {
		return
	}
	label := "owned (handed over from " + from + ")"
	if it.Op == plan.OK {
		if len(readers) > 0 {
			it.Status = fmt.Sprintf("owned (handed over from %s; shared with %s)", from, strings.Join(readers, ", "))
		} else {
			it.Status = label
		}
		return
	}
	if it.Op == plan.Update {
		it.Notes = append(it.Notes, label)
	}
}

// sharing reports whether this setup reads another setup's cost export.
func (e *Env) sharing() bool { return e.Cfg.CostExport.SharedWith != "" }

// sharedBucketRegion is the region of the cost export bucket: the setup's region when it owns the
// bucket, else where the shared bucket is (the setup's region while it doesn't exist yet).
func (e *Env) sharedBucketRegion(ctx context.Context) (string, error) {
	if !e.sharing() {
		return e.Cfg.Region, nil
	}
	if e.bucketRegion == "" {
		region, exists, err := e.C.BucketRegion(ctx, e.Cfg.CostExport.Bucket)
		if err != nil {
			return "", fmt.Errorf("finding the region of bucket %s: %w", e.Cfg.CostExport.Bucket, err)
		}
		if !exists {
			return e.Cfg.Region, nil
		}
		e.bucketRegion = region
	}
	return e.bucketRegion, nil
}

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

type exportGetter interface {
	GetExport(context.Context, *bcmdataexports.GetExportInput, ...func(*bcmdataexports.Options)) (*bcmdataexports.GetExportOutput, error)
}

// sharedExport checks an export another setup owns: it must write where cost_export says. If the
// tagged owner no longer exists in liveIDs, it offers an update to claim the export.
func (e *Env) sharedExport(ctx context.Context, c exportGetter, it *plan.Item, arn, id string, want *etypes.Export, liveIDs []string) error {
	if id == "" {
		e.shared(it, true, id)
		return nil
	}
	got, err := c.GetExport(ctx, &bcmdataexports.GetExportInput{ExportArn: aws.String(arn)})
	if err != nil {
		return fmt.Errorf("reading cost export %s: %w", e.Cfg.CostExport.Name, err)
	}
	if d := destinationDiff(got.Export, want); len(d) > 0 {
		it.Op, it.Status = plan.Conflict, "writes elsewhere than cost_export says ("+strings.Join(d, ", ")+")"
		return nil
	}
	if !slices.Contains(liveIDs, id) {
		e.claimOrphan(it, id, func(ctx context.Context) error {
			return tagExport(ctx, e.C.Exports, arn, e.Cfg.ID)
		})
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
