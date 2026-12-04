package account

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bcmdataexports"
	etypes "github.com/aws/aws-sdk-go-v2/service/bcmdataexports/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	stypes "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// ExportQuery is the CUR 2.0 query: only the columns the reports need.
const ExportQuery = "SELECT bill_billing_entity, bill_billing_period_start_date, line_item_usage_account_id, " +
	"line_item_usage_start_date, line_item_product_code, line_item_usage_type, line_item_operation, " +
	"line_item_iam_principal, line_item_unblended_cost, product, tags FROM COST_AND_USAGE_REPORT"

var exportTable = map[string]map[string]string{"COST_AND_USAGE_REPORT": {
	"TIME_GRANULARITY":                      "HOURLY",
	"INCLUDE_IAM_PRINCIPAL_DATA":            "TRUE",
	"INCLUDE_RESOURCES":                     "FALSE",
	"INCLUDE_SPLIT_COST_ALLOCATION_DATA":    "FALSE",
	"INCLUDE_MANUAL_DISCOUNT_COMPATIBILITY": "FALSE",
	"INCLUDE_CAPACITY_RESERVATION_DATA":     "FALSE",
}}

func (e *Env) costExport(ctx context.Context) ([]*plan.Item, error) {
	var ids []string
	var loaded bool
	liveIDs := func() ([]string, error) {
		if !loaded {
			got, err := SetupIDs(ctx, e.C.IAM)
			if err != nil {
				return nil, err
			}
			ids, loaded = got, true
		}
		return ids, nil
	}
	b, err := e.bucket(ctx, liveIDs)
	if err != nil {
		return nil, err
	}
	if x, err := e.export(ctx, liveIDs); err != nil {
		return nil, err
	} else {
		items := []*plan.Item{b, x}
		if e.sharing() && b.Op == plan.Info && x.Op == plan.Info {
			region, err := e.sharedBucketRegion(ctx)
			if err != nil {
				return nil, err
			}
			m, err := e.readerMarkerItem(ctx, e.C.S3In(region), e.Cfg.CostExport.Bucket)
			if err != nil {
				return nil, err
			}
			items = append(items, m)
		}
		return items, nil
	}
}

// BucketID returns the bucket's bedrock-admin:id, its region and whether the bucket exists.
func BucketID(ctx context.Context, c *awsx.Clients, bucket string) (id, region string, exists bool, err error) {
	tags, region, exists, err := bucketTags(ctx, c, bucket)
	return tags[policy.IDTag], region, exists, err
}

// bucketTags returns the bucket's tags, its region and whether the bucket exists.
func bucketTags(ctx context.Context, c *awsx.Clients, bucket string) (tags map[string]string, region string, exists bool, err error) {
	region, exists, err = c.BucketRegion(ctx, bucket)
	if err != nil {
		return nil, "", false, fmt.Errorf("checking bucket %s: %w", bucket, err)
	}
	if !exists {
		return nil, "", false, nil
	}
	t, err := c.S3In(region).GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: aws.String(bucket)})
	if err != nil {
		if awsx.IsNotFound(err) {
			return map[string]string{}, region, true, nil
		}
		return nil, region, true, fmt.Errorf("reading tags of bucket %s: %w", bucket, err)
	}
	tags = map[string]string{}
	for _, tag := range t.TagSet {
		tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}
	return tags, region, true, nil
}

// tagUpdate returns the tags the bucket should have, keeping the ones it has, and what changes, or
// nil if every tag in want is already set.
func tagUpdate(have, want map[string]string) (map[string]string, []string) {
	var d []string
	for _, k := range slices.Sorted(maps.Keys(want)) {
		switch v, ok := have[k]; {
		case !ok:
			d = append(d, fmt.Sprintf("tag %s missing", k))
		case v != want[k]:
			d = append(d, fmt.Sprintf("tag %s is %q, the file says %q", k, v, want[k]))
		}
	}
	if len(d) == 0 {
		return nil, nil
	}
	merged := maps.Clone(have)
	if merged == nil {
		merged = map[string]string{}
	}
	maps.Copy(merged, want)
	return merged, d
}

func (e *Env) bucket(ctx context.Context, liveIDs func() ([]string, error)) (*plan.Item, error) {
	bucket := e.Cfg.CostExport.Bucket
	it := e.item("1.1", "cost export bucket "+bucket)
	tags, region, exists, err := bucketTags(ctx, e.C, bucket)
	if err != nil {
		if awsx.ErrorCode(err) == "Forbidden" || awsx.IsAccessDenied(err) {
			it.Op, it.Status = plan.Conflict, "the name is taken by a bucket you can't read (another account?)"
			return it, nil
		}
		return nil, err
	}
	id := tags[policy.IDTag]
	pol := policy.CurBucket(bucket, e.C.Account)
	sharing := e.sharing() && id != e.Cfg.ID
	if sharing && !exists {
		e.shared(it, false, id)
		return it, nil
	}
	if !exists {
		it.Op, it.Details = plan.Create, []string{"create (private, writable only by Data Exports)"}
		want := maps.Clone(e.Cfg.CostExport.Tags)
		if want == nil {
			want = map[string]string{}
		}
		want[policy.IDTag] = e.Cfg.ID
		for _, k := range slices.Sorted(maps.Keys(e.Cfg.CostExport.Tags)) {
			it.Details = append(it.Details, fmt.Sprintf("tag %s=%s", k, e.Cfg.CostExport.Tags[k]))
		}
		it.Apply = func(ctx context.Context) error {
			in := &s3.CreateBucketInput{Bucket: aws.String(bucket)}
			if e.Cfg.Region != "us-east-1" {
				in.CreateBucketConfiguration = &stypes.CreateBucketConfiguration{
					LocationConstraint: stypes.BucketLocationConstraint(e.Cfg.Region)}
			}
			if _, err := e.C.S3.CreateBucket(ctx, in); err != nil {
				if awsx.ErrorCode(err) == "OperationAborted" {
					return fmt.Errorf("creating bucket %s: S3 is still releasing this name (deleted recently, maybe in another region); run apply again in a few minutes: %w", bucket, err)
				}
				return fmt.Errorf("creating bucket %s: %w", bucket, err)
			}
			return e.fixBucket(ctx, bucket, pol, true, true, want)
		}
		return it, nil
	}
	if sharing {
		// A reader may read a bucket in another region: the export covers the whole account.
		e.bucketRegion = region
	}
	if region != e.Cfg.Region && !sharing {
		it.Op = plan.Conflict
		it.Status = fmt.Sprintf("exists in %s, but region is %s (managed by %q); delete the bucket or set cost_export.bucket to another name",
			region, e.Cfg.Region, id)
		return it, nil
	}
	if sharing {
		if id != "" {
			ids, err := liveIDs()
			if err != nil {
				return nil, err
			}
			if !slices.Contains(ids, id) {
				e.claimOrphan(it, id, func(ctx context.Context) error {
					merged, _ := tagUpdate(tags, map[string]string{policy.IDTag: e.Cfg.ID})
					return e.fixBucket(ctx, bucket, "", false, false, merged)
				})
				return it, nil
			}
		}
		e.shared(it, true, id)
		return it, nil
	}
	if !e.owned(it, id) {
		return it, nil
	}
	var fixPolicy, fixPAB bool
	p, err := e.C.S3.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: aws.String(bucket)})
	switch {
	case awsx.IsNotFound(err):
		fixPolicy = true
		it.Details = append(it.Details, "bucket policy missing")
	case err != nil:
		return nil, fmt.Errorf("reading the policy of bucket %s: %w", bucket, err)
	case !policy.Equal(aws.ToString(p.Policy), pol):
		fixPolicy = true
		it.Details = append(it.Details, "bucket policy changed outside the file")
	}
	pab, err := e.C.S3.GetPublicAccessBlock(ctx, &s3.GetPublicAccessBlockInput{Bucket: aws.String(bucket)})
	if err != nil && !awsx.IsNotFound(err) {
		return nil, fmt.Errorf("reading the public access block of %s: %w", bucket, err)
	}
	if err != nil || !allBlocked(pab.PublicAccessBlockConfiguration) {
		fixPAB = true
		it.Details = append(it.Details, "public access not fully blocked")
	}
	newTags, tagDetails := tagUpdate(tags, e.Cfg.CostExport.Tags)
	it.Details = append(it.Details, tagDetails...)
	if fixPolicy || fixPAB || newTags != nil {
		it.Op = plan.Update
		it.Apply = func(ctx context.Context) error { return e.fixBucket(ctx, bucket, pol, fixPolicy, fixPAB, newTags) }
	}
	markHandedOver(it, e.Cfg.CostExport.SharedWith, nil)
	return it, nil
}

func allBlocked(c *stypes.PublicAccessBlockConfiguration) bool {
	return c != nil && aws.ToBool(c.BlockPublicAcls) && aws.ToBool(c.IgnorePublicAcls) &&
		aws.ToBool(c.BlockPublicPolicy) && aws.ToBool(c.RestrictPublicBuckets)
}

// fixBucket sets what's flagged; tags, when not nil, replace all the bucket's tags.
func (e *Env) fixBucket(ctx context.Context, bucket, pol string, fixPolicy, fixPAB bool, tags map[string]string) error {
	if fixPAB {
		if _, err := e.C.S3.PutPublicAccessBlock(ctx, &s3.PutPublicAccessBlockInput{Bucket: aws.String(bucket),
			PublicAccessBlockConfiguration: &stypes.PublicAccessBlockConfiguration{BlockPublicAcls: aws.Bool(true),
				IgnorePublicAcls: aws.Bool(true), BlockPublicPolicy: aws.Bool(true), RestrictPublicBuckets: aws.Bool(true)}}); err != nil {
			return fmt.Errorf("blocking public access to %s: %w", bucket, err)
		}
	}
	if fixPolicy {
		if _, err := e.C.S3.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String(bucket), Policy: aws.String(pol)}); err != nil {
			return fmt.Errorf("setting the policy of %s: %w", bucket, err)
		}
	}
	if tags != nil {
		var set []stypes.Tag
		for _, k := range slices.Sorted(maps.Keys(tags)) {
			set = append(set, stypes.Tag{Key: aws.String(k), Value: aws.String(tags[k])})
		}
		if _, err := e.C.S3.PutBucketTagging(ctx, &s3.PutBucketTaggingInput{Bucket: aws.String(bucket),
			Tagging: &stypes.Tagging{TagSet: set}}); err != nil {
			return fmt.Errorf("tagging %s: %w", bucket, err)
		}
	}
	return nil
}

func (e *Env) wantExport() *etypes.Export {
	return &etypes.Export{
		Name:        aws.String(e.Cfg.CostExport.Name),
		Description: aws.String("CUR 2.0 with IAM principal data, for per-person Bedrock reporting (bedrock-admin)"),
		DataQuery:   &etypes.DataQuery{QueryStatement: aws.String(ExportQuery), TableConfigurations: exportTable},
		DestinationConfigurations: &etypes.DestinationConfigurations{S3Destination: &etypes.S3Destination{
			S3Bucket: aws.String(e.Cfg.CostExport.Bucket), S3Prefix: aws.String(e.Cfg.CostExport.Prefix),
			S3Region: aws.String(e.Cfg.Region),
			S3OutputConfigurations: &etypes.S3OutputConfigurations{OutputType: etypes.S3OutputTypeCustom,
				Format: etypes.FormatOptionParquet, Compression: etypes.CompressionOptionParquet,
				Overwrite: etypes.OverwriteOptionOverwriteReport}}},
		RefreshCadence: &etypes.RefreshCadence{Frequency: etypes.FrequencyOptionSynchronous},
	}
}

// FindExport returns the ARN of the export with this name, or "".
func FindExport(ctx context.Context, c *bcmdataexports.Client, name string) (string, error) {
	p := bcmdataexports.NewListExportsPaginator(c, &bcmdataexports.ListExportsInput{})
	for p.HasMorePages() {
		r, err := p.NextPage(ctx)
		if err != nil {
			return "", fmt.Errorf("listing cost exports: %w", err)
		}
		for _, x := range r.Exports {
			if aws.ToString(x.ExportName) == name {
				return aws.ToString(x.ExportArn), nil
			}
		}
	}
	return "", nil
}

// ExportID returns the bedrock-admin:id tag of an export.
func ExportID(ctx context.Context, c *bcmdataexports.Client, arn string) (string, error) {
	r, err := c.ListTagsForResource(ctx, &bcmdataexports.ListTagsForResourceInput{ResourceArn: aws.String(arn)})
	if err != nil {
		return "", fmt.Errorf("reading tags of %s: %w", arn, err)
	}
	for _, t := range r.ResourceTags {
		if aws.ToString(t.Key) == policy.IDTag {
			return aws.ToString(t.Value), nil
		}
	}
	return "", nil
}

func (e *Env) export(ctx context.Context, liveIDs func() ([]string, error)) (*plan.Item, error) {
	name := e.Cfg.CostExport.Name
	it := e.item("1.1", "cost export "+name)
	want := e.wantExport()
	if e.sharing() {
		if ok, err := e.newSetupOnly(ctx, it); err != nil || !ok {
			return it, err
		}
		region, err := e.sharedBucketRegion(ctx)
		if err != nil {
			return nil, err
		}
		want.DestinationConfigurations.S3Destination.S3Region = aws.String(region)
	}
	arn, err := FindExport(ctx, e.C.Exports, name)
	if err != nil {
		return nil, err
	}
	if arn == "" && e.sharing() {
		e.shared(it, false, "")
		return it, nil
	}
	if arn == "" {
		if full, err := e.exportQuotaFull(ctx, it, liveIDs); err != nil || full {
			return it, err
		}
		it.Op = plan.Create
		it.Details = []string{fmt.Sprintf("create (CUR 2.0, Parquet, to s3://%s/%s)", e.Cfg.CostExport.Bucket, e.Cfg.ExportPrefix())}
		it.Apply = func(ctx context.Context) error {
			_, err := e.C.Exports.CreateExport(ctx, &bcmdataexports.CreateExportInput{Export: want,
				ResourceTags: []etypes.ResourceTag{{Key: aws.String(policy.IDTag), Value: aws.String(e.Cfg.ID)}}})
			if err != nil {
				return fmt.Errorf("creating cost export %s: %w", name, err)
			}
			return nil
		}
		return e.guardRename(ctx, it)
	}
	id, err := ExportID(ctx, e.C.Exports, arn)
	if err != nil {
		return nil, err
	}
	if e.sharing() && id != e.Cfg.ID {
		var ids []string
		if id != "" {
			if ids, err = liveIDs(); err != nil {
				return nil, err
			}
		}
		if err := e.sharedExport(ctx, e.C.Exports, it, arn, id, want, ids); err != nil {
			return nil, err
		}
		if it.Op == plan.Info && id != "" {
			w, err := ownerWarning(ctx, e.C.Lambda, id)
			if err != nil {
				return nil, err
			}
			if w != "" {
				it.Warnings = append(it.Warnings, w)
			}
		}
		return it, nil
	}
	if !e.owned(it, id) {
		return it, nil
	}
	got, err := e.C.Exports.GetExport(ctx, &bcmdataexports.GetExportInput{ExportArn: aws.String(arn)})
	if err != nil {
		return nil, fmt.Errorf("reading cost export %s: %w", name, err)
	}
	if d := exportDiff(got.Export, want); len(d) > 0 {
		it.Op, it.Details = plan.Update, d
		it.Apply = func(ctx context.Context) error {
			w := *want
			w.ExportArn = aws.String(arn)
			if _, err := e.C.Exports.UpdateExport(ctx, &bcmdataexports.UpdateExportInput{ExportArn: aws.String(arn), Export: &w}); err != nil {
				return fmt.Errorf("updating cost export %s: %w", name, err)
			}
			return nil
		}
	}
	var users []string
	if got.Export.DestinationConfigurations != nil && got.Export.DestinationConfigurations.S3Destination != nil {
		users, err = BucketUsers(ctx, e.C, aws.ToString(got.Export.DestinationConfigurations.S3Destination.S3Bucket), e.Cfg.ID)
		if err != nil {
			return nil, err
		}
		change := ""
		if len(destinationDiff(got.Export, want)) > 0 {
			change = "changing its destination"
		}
		guardShared(it, users, change)
	}
	markHandedOver(it, e.Cfg.CostExport.SharedWith, users)
	return it, nil
}

// guardRename keeps an owner from creating a new export, under a new cost_export.name, while other
// setups read the old one in the same bucket.
func (e *Env) guardRename(ctx context.Context, it *plan.Item) (*plan.Item, error) {
	users, err := BucketUsers(ctx, e.C, e.Cfg.CostExport.Bucket, e.Cfg.ID)
	if err != nil || len(users) == 0 {
		return it, err
	}
	old, err := exportsTo(ctx, e.C.Exports, e.Cfg.CostExport.Bucket)
	if err != nil {
		return nil, err
	}
	if len(old) == 0 {
		it.Notes = append(it.Notes, "shared with "+strings.Join(users, ", "))
		return it, nil
	}
	guardShared(it, users, "renaming "+strings.Join(old, ", "))
	return it, nil
}

// exportsTo returns the names of the cost exports that write to bucket.
// ExportQuota is how many cost exports AWS allows in one account.
const ExportQuota = 5

// exportRef is one of the account's cost exports: its bedrock-admin:id tag ("" when untagged) and
// the region of its destination bucket.
type exportRef struct {
	name, id, region string
}

// exportQuotaFull turns the item into a conflict when the account already has ExportQuota cost
// exports, so plan says so before apply creates the bucket and fails on the export. The conflict
// names the setups whose export this one could read with cost_export.shared_with.
func (e *Env) exportQuotaFull(ctx context.Context, it *plan.Item, liveIDs func() ([]string, error)) (bool, error) {
	var arns []string
	p := bcmdataexports.NewListExportsPaginator(e.C.Exports, &bcmdataexports.ListExportsInput{})
	for p.HasMorePages() {
		r, err := p.NextPage(ctx)
		if err != nil {
			return false, fmt.Errorf("listing cost exports: %w", err)
		}
		for _, x := range r.Exports {
			arns = append(arns, aws.ToString(x.ExportArn))
		}
	}
	if len(arns) < ExportQuota {
		return false, nil
	}
	refs := make([]exportRef, 0, len(arns))
	for _, arn := range arns {
		id, err := ExportID(ctx, e.C.Exports, arn)
		if err != nil {
			return false, err
		}
		got, err := e.C.Exports.GetExport(ctx, &bcmdataexports.GetExportInput{ExportArn: aws.String(arn)})
		if err != nil {
			return false, fmt.Errorf("reading cost export %s: %w", arn, err)
		}
		ref := exportRef{name: aws.ToString(got.Export.Name), id: id}
		if d := got.Export.DestinationConfigurations; d != nil && d.S3Destination != nil {
			ref.region = aws.ToString(d.S3Destination.S3Region)
		}
		refs = append(refs, ref)
	}
	ids, err := liveIDs()
	if err != nil {
		return false, err
	}
	it.Op, it.Status = plan.Conflict, quotaStatus(refs, ids, e.Cfg.ID, e.Cfg.Region)
	return true, nil
}

// quotaStatus explains a full export quota and lists the live setups, other than self, whose export
// can be shared: those whose bucket is in region first (no cross-region reads), then the others with
// their region.
func quotaStatus(refs []exportRef, liveIDs []string, self, region string) string {
	var here, away []string
	where := map[string]string{}
	for _, r := range refs {
		if r.id == "" || r.id == self || !slices.Contains(liveIDs, r.id) || where[r.id] != "" {
			continue
		}
		where[r.id] = r.region
		if r.region == region {
			here = append(here, r.id)
		} else {
			away = append(away, r.id)
		}
	}
	slices.Sort(here)
	slices.SortFunc(away, func(a, b string) int { return strings.Compare(where[a]+"/"+a, where[b]+"/"+b) })
	msg := fmt.Sprintf("the account already has %d cost exports, the most AWS allows", len(refs))
	owners := slices.Concat(here, away)
	if len(owners) == 0 {
		return msg + "; none belongs to a bedrock-admin setup to share, so delete one you don't need"
	}
	msg += fmt.Sprintf("; read another setup's instead: set cost_export.shared_with: %s in the file", owners[0])
	if len(owners) > 1 || len(here) == 0 {
		labels := make([]string, len(owners))
		for i, o := range owners {
			labels[i] = o + " (" + where[o] + ")"
		}
		msg += " (setups with an export: " + strings.Join(labels, ", ") + ")"
	}
	return msg
}

func exportsTo(ctx context.Context, c *bcmdataexports.Client, bucket string) ([]string, error) {
	var out []string
	p := bcmdataexports.NewListExportsPaginator(c, &bcmdataexports.ListExportsInput{})
	for p.HasMorePages() {
		r, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing cost exports: %w", err)
		}
		for _, x := range r.Exports {
			got, err := c.GetExport(ctx, &bcmdataexports.GetExportInput{ExportArn: x.ExportArn})
			if err != nil {
				return nil, fmt.Errorf("reading cost export %s: %w", aws.ToString(x.ExportName), err)
			}
			if d := got.Export.DestinationConfigurations; d != nil && d.S3Destination != nil &&
				strings.EqualFold(aws.ToString(d.S3Destination.S3Bucket), bucket) {
				out = append(out, aws.ToString(x.ExportName))
			}
		}
	}
	return out, nil
}

func exportDiff(got, want *etypes.Export) []string {
	d := destinationDiff(got, want)
	if slices.Equal(d, []string{"destination missing"}) {
		return d
	}
	g := got.DestinationConfigurations.S3Destination
	if o := g.S3OutputConfigurations; o == nil || o.Format != etypes.FormatOptionParquet || o.Overwrite != etypes.OverwriteOptionOverwriteReport {
		d = append(d, "output format changed outside the file")
	}
	if got.DataQuery == nil || normalizeSQL(aws.ToString(got.DataQuery.QueryStatement)) != normalizeSQL(ExportQuery) {
		d = append(d, "columns changed outside the file")
	} else if t := got.DataQuery.TableConfigurations["COST_AND_USAGE_REPORT"]; t["INCLUDE_IAM_PRINCIPAL_DATA"] != "TRUE" {
		d = append(d, "IAM principal data not included")
	}
	return d
}

func normalizeSQL(s string) string { return strings.Join(strings.Fields(strings.ToUpper(s)), " ") }
