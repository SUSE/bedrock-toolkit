package admincli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/organizations"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	stypes "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/spf13/cobra"

	"github.com/SUSE/bedrock-toolkit/internal/account"
	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

var (
	orgIDRe   = regexp.MustCompile(`^o-[a-z0-9]{10,32}$`)
	accountRe = regexp.MustCompile(`^\d{12}$`)
)

func (a *App) fleetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "fleet",
		Short: "Create the central report bucket and read the setups' reports",
		Long: `fleet is for the central admin who collects reports from many setups (accounts and ids), and for
the admins who may read some of them.

  bedrock-admin fleet init     create the bucket other setups report to (bedrock-reports-<account>)
  bedrock-admin fleet report   show the latest report of every setup you may read
  bedrock-admin fleet group    let a group admin read a team's setups (add, remove, list, show, use)

Admins of the setups then add the report: section that fleet init prints to their bedrock.yaml and
run bedrock-admin apply. They can write their own account's reports only, and read them with
fleet report --bucket. A group admin reads the setups of their groups, read-only, through the
group's S3 access point (fleet group use). The central admin reads everything.
None of them needs a bedrock.yaml; they use --profile (or AWS_PROFILE): the central account's for
init and group add or remove, the reader's own otherwise.
With -f, they use the file's profile, and its region when the profile has none.
fleet init tags the bucket, so later the central admin's commands find it without --bucket or --region.`,
	}
	cmd.AddCommand(a.fleetInitCmd(), a.fleetReportCmd(), a.fleetGroupCmd())
	return cmd
}

// fleetClients connects to the central account. Fleet commands need no bedrock.yaml, but one given
// with -f supplies the profile and, when the profile has none, the region. The clients use
// us-east-1 when nothing gives a region; fleetBucket then picks the bucket's own region.
func (a *App) fleetClients(ctx context.Context, region string) (*awsx.Clients, error) {
	if a.File != "" {
		cfg, err := a.load()
		if err != nil {
			return nil, err
		}
		a.fleetCfg = cfg
	}
	return a.connect(ctx, a.fleetCfg, a.fleetClientRegion(ctx, region), "")
}

// fleetClientRegion is --region, else fleetRegion, else us-east-1.
func (a *App) fleetClientRegion(ctx context.Context, region string) string {
	if region == "" {
		region = a.fleetRegion(ctx)
	}
	if region == "" {
		region = "us-east-1"
	}
	return region
}

// fleetRegion is the profile's region, else the region of the file given with -f.
func (a *App) fleetRegion(ctx context.Context) string {
	if r := a.profileRegion(ctx, a.fleetCfg); r != "" {
		return r
	}
	if a.fleetCfg != nil {
		return a.fleetCfg.Region
	}
	return ""
}

// reportBucket is a central report bucket and its region.
type reportBucket struct{ Name, Region string }

// findReportBuckets lists the account's buckets that fleet init tagged as report buckets.
func findReportBuckets(ctx context.Context, c *awsx.Clients) ([]reportBucket, error) {
	var all []reportBucket
	pg := s3.NewListBucketsPaginator(c.S3, &s3.ListBucketsInput{MaxBuckets: aws.Int32(1000)})
	for pg.HasMorePages() {
		page, err := pg.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing the account's buckets: %w", err)
		}
		for _, b := range page.Buckets {
			all = append(all, reportBucket{aws.ToString(b.Name), aws.ToString(b.BucketRegion)})
		}
	}
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		found []reportBucket
		first error
	)
	sem := make(chan struct{}, 8)
	for _, b := range all {
		wg.Add(1)
		sem <- struct{}{}
		go func(b reportBucket) {
			defer func() { <-sem; wg.Done() }()
			if b.Region == "" {
				r, ok, err := c.BucketRegion(ctx, b.Name)
				if err != nil || !ok {
					return
				}
				b.Region = r
			}
			t, err := c.S3In(b.Region).GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: aws.String(b.Name)})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case awsx.IsNotFound(err) || awsx.IsAccessDenied(err):
			case err != nil:
				if first == nil {
					first = fmt.Errorf("reading the tags of %s: %w", b.Name, err)
				}
			case hasTag(t.TagSet, policy.ReportBucketTag):
				found = append(found, b)
			}
		}(b)
	}
	wg.Wait()
	if first != nil {
		return nil, first
	}
	sort.Slice(found, func(i, j int) bool { return found[i].Name < found[j].Name })
	return found, nil
}

func hasTag(tags []stypes.Tag, key string) bool {
	for _, t := range tags {
		if aws.ToString(t.Key) == key {
			return true
		}
	}
	return false
}

// DefaultReportBucket is the bucket fleet init creates without --bucket.
func DefaultReportBucket(account string) string { return "bedrock-reports-" + account }

// pickReportBucket chooses the bucket when --bucket isn't given.
func pickReportBucket(found []reportBucket, account string) (reportBucket, error) {
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return reportBucket{}, fmt.Errorf("no report bucket in account %s: create one with fleet init, or pass --bucket", account)
	}
	var names []string
	for _, b := range found {
		names = append(names, b.Name+" ("+b.Region+")")
	}
	return reportBucket{}, fmt.Errorf("account %s has %d report buckets: %s; pass --bucket", account, len(found), strings.Join(names, ", "))
}

// fleetBucket resolves --bucket and --region: without --bucket it finds the tagged bucket, or, for
// fleet init (create) when there is none, uses DefaultReportBucket; without --region it uses the
// bucket's region, or, for a new bucket, fleetRegion. exists reports whether the bucket exists.
func (a *App) fleetBucket(ctx context.Context, c *awsx.Clients, bucket, region string, create bool) (b reportBucket, exists bool, err error) {
	if bucket == "" {
		found, err := findReportBuckets(ctx, c)
		if err != nil {
			return b, false, err
		}
		if len(found) == 0 && create {
			bucket = DefaultReportBucket(c.Account)
		} else if b, err = pickReportBucket(found, c.Account); err != nil {
			return b, false, err
		}
		if bucket == "" {
			if region != "" && region != b.Region {
				return b, false, fmt.Errorf("bucket %s is in %s, not %s", b.Name, b.Region, region)
			}
			a.info("Using report bucket %s in %s.\n", b.Name, b.Region)
			return b, true, nil
		}
	}
	got, exists, err := c.BucketRegion(ctx, bucket)
	switch {
	case awsx.IsAccessDenied(err):
		return b, false, fmt.Errorf("bucket %s belongs to another account; pick another name with --bucket", bucket)
	case err != nil:
		return b, false, fmt.Errorf("reading bucket %s: %w", bucket, err)
	case exists && region != "" && got != region:
		return b, false, fmt.Errorf("bucket %s is in %s; pass --region %s", bucket, got, got)
	case exists:
		return reportBucket{bucket, got}, true, nil
	}
	if region == "" {
		region = a.fleetRegion(ctx)
	}
	if region == "" {
		return b, false, errors.New("no region: the profile has none; pass --region")
	}
	return reportBucket{bucket, region}, false, nil
}

func (a *App) fleetInitCmd() *cobra.Command {
	var bucket, region, orgID string
	var accounts []string
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Create or fix the central report bucket",
		Long: `fleet init creates the central report bucket in the profile's account, or fixes its settings:
public access blocked, objects owned by the bucket owner, versioning on (every report is kept),
default encryption (SSE-S3) and a bucket policy. The policy lets each account of your AWS
organization (or of --accounts) write reports under its own account ID only, and read and list
that account's reports (setup admins; IAM in their account decides who). It delegates reads to the
account's access points, one per fleet group (bedrock-<group>), whose policies let the group's
readers read only its members' reports. fleet init puts each group's access point and policy back
when they drifted, and deletes bedrock-* access points of the bucket that have no group.
Nothing expires: delete old versions yourself if you want to.

It tags the bucket bedrock-admin:report-bucket, so without --bucket fleet init and fleet report
find it (when the account has exactly one). Without --bucket and no tagged bucket, fleet init
creates bedrock-reports-<account>. --org-id defaults to the profile's organization. It asks before changing anything unless --yes
is given; --dry-run only shows what it would do.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if orgID != "" && len(accounts) > 0 {
				return errors.New("pass --org-id or --accounts, not both")
			}
			if orgID != "" && !orgIDRe.MatchString(orgID) {
				return fmt.Errorf("--org-id: not an organization ID (o-...): %q", orgID)
			}
			for _, acc := range accounts {
				if !accountRe.MatchString(acc) {
					return fmt.Errorf("--accounts: not a 12-digit account ID: %q", acc)
				}
			}
			c, err := a.fleetClients(ctx, region)
			if err != nil {
				return err
			}
			rb, exists, err := a.fleetBucket(ctx, c, bucket, region, true)
			if err != nil {
				return err
			}
			if orgID == "" && len(accounts) == 0 {
				o, err := organizations.NewFromConfig(c.Cfg).DescribeOrganization(ctx, &organizations.DescribeOrganizationInput{})
				if err != nil {
					return fmt.Errorf("reading the profile's organization (pass --org-id or --accounts): %w", err)
				}
				orgID = aws.ToString(o.Organization.Id)
			}
			items, err := reportBucketItems(ctx, c, rb, exists, policy.ReportBucketPolicy(rb.Name, c.Account, orgID, accounts))
			if err != nil {
				return err
			}
			var problems []string
			if exists {
				gi, probs, err := reconcileGroups(ctx, accessPoints(c, rb.Region), c.S3In(rb.Region), c.Account, rb.Region, rb.Name, a.Now)
				if err != nil {
					return err
				}
				items, problems = append(items, gi...), probs
			}
			defer a.warnAll(problems)
			who := "accounts of organization " + orgID
			if len(accounts) > 0 {
				who = "accounts " + strings.Join(accounts, ", ")
			}
			p := &plan.Plan{Header: fmt.Sprintf("Central report bucket s3://%s in %s (account %s), written by %s", rb.Name, rb.Region, c.Account, who),
				Items: items}
			if _, err := a.applyPlan(ctx, p, "fleet init"); err != nil || a.DryRun {
				return err
			}
			a.info("\nAdmins of the setups add this to their bedrock.yaml, then run bedrock-admin apply:\n\n"+
				"  report:\n    bucket: %s\n    region: %s\n\n"+
				"(their reports list each user's email; add include_emails: false under it to send counts only)\n", rb.Name, rb.Region)
			return nil
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&bucket, "bucket", "", "name of the central report bucket (default: the one fleet init tagged, else bedrock-reports-<account>)")
	fl.StringVar(&region, "region", "", "region of a new bucket (default: the profile's; an existing bucket's own)")
	fl.StringVar(&orgID, "org-id", "", "AWS organization whose accounts may report (default: the profile's)")
	fl.StringSliceVar(&accounts, "accounts", nil, "account IDs that may report, instead of an organization")
	return cmd
}

// reportBucketItems returns the plan for the central report bucket.
func reportBucketItems(ctx context.Context, c *awsx.Clients, rb reportBucket, exists bool, pol string) ([]*plan.Item, error) {
	bucket, region := rb.Name, rb.Region
	b := &plan.Item{Section: "account", Target: "bucket " + bucket, Op: plan.OK}
	s := &plan.Item{Section: "account", Target: "settings of " + bucket, Op: plan.OK}
	pi := &plan.Item{Section: "account", Target: "policy of " + bucket, Op: plan.OK}
	s3c := c.S3In(region)
	tagged := false
	if exists {
		if _, err := s3c.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket), ExpectedBucketOwner: aws.String(c.Account)}); err != nil {
			return nil, fmt.Errorf("bucket %s isn't in account %s; pick another name: %w", bucket, c.Account, err)
		}
		t, err := s3c.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: aws.String(bucket)})
		if err != nil && !awsx.IsNotFound(err) {
			return nil, fmt.Errorf("reading the tags of %s: %w", bucket, err)
		}
		if err == nil {
			for _, tag := range t.TagSet {
				if aws.ToString(tag.Key) == policy.IDTag {
					return nil, fmt.Errorf("bucket %s belongs to setup %s (its cost export); pick another name", bucket, aws.ToString(tag.Value))
				}
			}
			tagged = hasTag(t.TagSet, policy.ReportBucketTag)
		}
	}
	if !exists {
		b.Op, b.Details = plan.Create, []string{"create in " + region}
		b.Apply = func(ctx context.Context) error {
			in := &s3.CreateBucketInput{Bucket: aws.String(bucket), ObjectOwnership: stypes.ObjectOwnershipBucketOwnerEnforced}
			if region != "us-east-1" {
				in.CreateBucketConfiguration = &stypes.CreateBucketConfiguration{LocationConstraint: stypes.BucketLocationConstraint(region)}
			}
			if _, err := s3c.CreateBucket(ctx, in); err != nil {
				return fmt.Errorf("creating bucket %s: %w", bucket, err)
			}
			return nil
		}
		s.Op, s.Details = plan.Create, []string{"block public access, bucket owner owns objects, versioning, SSE-S3, tag " + policy.ReportBucketTag}
		s.Apply = func(ctx context.Context) error {
			return fixReportBucket(ctx, s3c, bucket, true, true, true, true, true)
		}
		pi.Op, pi.Details = plan.Create, []string{"set"}
		pi.Apply = func(ctx context.Context) error { return putPolicy(ctx, s3c, bucket, pol) }
		return []*plan.Item{b, s, pi}, nil
	}

	var fixPAB, fixOwner, fixVersioning, fixSSE bool
	pab, err := s3c.GetPublicAccessBlock(ctx, &s3.GetPublicAccessBlockInput{Bucket: aws.String(bucket)})
	if err != nil && !awsx.IsNotFound(err) {
		return nil, fmt.Errorf("reading the public access block of %s: %w", bucket, err)
	}
	if err != nil || !allBlocked(pab.PublicAccessBlockConfiguration) {
		fixPAB = true
		s.Details = append(s.Details, "public access not fully blocked")
	}
	oc, err := s3c.GetBucketOwnershipControls(ctx, &s3.GetBucketOwnershipControlsInput{Bucket: aws.String(bucket)})
	if err != nil && !awsx.IsNotFound(err) && awsx.ErrorCode(err) != "OwnershipControlsNotFoundError" {
		return nil, fmt.Errorf("reading the ownership controls of %s: %w", bucket, err)
	}
	if err != nil || oc.OwnershipControls == nil || len(oc.OwnershipControls.Rules) == 0 ||
		oc.OwnershipControls.Rules[0].ObjectOwnership != stypes.ObjectOwnershipBucketOwnerEnforced {
		fixOwner = true
		s.Details = append(s.Details, "objects not owned by the bucket owner (BucketOwnerEnforced)")
	}
	v, err := s3c.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String(bucket)})
	if err != nil {
		return nil, fmt.Errorf("reading the versioning of %s: %w", bucket, err)
	}
	if v.Status != stypes.BucketVersioningStatusEnabled {
		fixVersioning = true
		s.Details = append(s.Details, "versioning off")
	}
	if _, err := s3c.GetBucketEncryption(ctx, &s3.GetBucketEncryptionInput{Bucket: aws.String(bucket)}); err != nil {
		if awsx.ErrorCode(err) != "ServerSideEncryptionConfigurationNotFoundError" {
			return nil, fmt.Errorf("reading the encryption of %s: %w", bucket, err)
		}
		fixSSE = true
		s.Details = append(s.Details, "no default encryption")
	}
	fixTag := !tagged
	if fixTag {
		s.Details = append(s.Details, "no "+policy.ReportBucketTag+" tag")
	}
	if fixPAB || fixOwner || fixVersioning || fixSSE || fixTag {
		s.Op = plan.Update
		s.Apply = func(ctx context.Context) error {
			return fixReportBucket(ctx, s3c, bucket, fixPAB, fixOwner, fixVersioning, fixSSE, fixTag)
		}
	}
	p, err := s3c.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: aws.String(bucket)})
	switch {
	case awsx.IsNotFound(err):
		pi.Op, pi.Details = plan.Create, []string{"set"}
	case err != nil:
		return nil, fmt.Errorf("reading the policy of %s: %w", bucket, err)
	case !policy.Equal(aws.ToString(p.Policy), pol):
		pi.Op, pi.Details = plan.Update, []string{"replace (it differs from what fleet init sets)"}
	}
	if pi.Op != plan.OK {
		pi.Apply = func(ctx context.Context) error { return putPolicy(ctx, s3c, bucket, pol) }
	}
	return []*plan.Item{b, s, pi}, nil
}

func fixReportBucket(ctx context.Context, s3c *s3.Client, bucket string, pab, owner, versioning, sse, tag bool) error {
	if pab {
		if _, err := s3c.PutPublicAccessBlock(ctx, &s3.PutPublicAccessBlockInput{Bucket: aws.String(bucket),
			PublicAccessBlockConfiguration: &stypes.PublicAccessBlockConfiguration{BlockPublicAcls: aws.Bool(true),
				IgnorePublicAcls: aws.Bool(true), BlockPublicPolicy: aws.Bool(true), RestrictPublicBuckets: aws.Bool(true)}}); err != nil {
			return fmt.Errorf("blocking public access to %s: %w", bucket, err)
		}
	}
	if owner {
		if _, err := s3c.PutBucketOwnershipControls(ctx, &s3.PutBucketOwnershipControlsInput{Bucket: aws.String(bucket),
			OwnershipControls: &stypes.OwnershipControls{Rules: []stypes.OwnershipControlsRule{
				{ObjectOwnership: stypes.ObjectOwnershipBucketOwnerEnforced}}}}); err != nil {
			return fmt.Errorf("setting the object ownership of %s: %w", bucket, err)
		}
	}
	if versioning {
		if _, err := s3c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(bucket),
			VersioningConfiguration: &stypes.VersioningConfiguration{Status: stypes.BucketVersioningStatusEnabled}}); err != nil {
			return fmt.Errorf("turning on versioning of %s: %w", bucket, err)
		}
	}
	if sse {
		if _, err := s3c.PutBucketEncryption(ctx, &s3.PutBucketEncryptionInput{Bucket: aws.String(bucket),
			ServerSideEncryptionConfiguration: &stypes.ServerSideEncryptionConfiguration{Rules: []stypes.ServerSideEncryptionRule{
				{ApplyServerSideEncryptionByDefault: &stypes.ServerSideEncryptionByDefault{SSEAlgorithm: stypes.ServerSideEncryptionAes256}}}}}); err != nil {
			return fmt.Errorf("setting the encryption of %s: %w", bucket, err)
		}
	}
	if tag {
		// Keep the bucket's other tags.
		var tags []stypes.Tag
		t, err := s3c.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: aws.String(bucket)})
		switch {
		case err == nil:
			tags = t.TagSet
		case !awsx.IsNotFound(err):
			return fmt.Errorf("reading the tags of %s: %w", bucket, err)
		}
		tags = append(tags, stypes.Tag{Key: aws.String(policy.ReportBucketTag), Value: aws.String("true")})
		if _, err := s3c.PutBucketTagging(ctx, &s3.PutBucketTaggingInput{Bucket: aws.String(bucket),
			Tagging: &stypes.Tagging{TagSet: tags}}); err != nil {
			return fmt.Errorf("tagging %s: %w", bucket, err)
		}
	}
	return nil
}

func allBlocked(c *stypes.PublicAccessBlockConfiguration) bool {
	return c != nil && aws.ToBool(c.BlockPublicAcls) && aws.ToBool(c.IgnorePublicAcls) &&
		aws.ToBool(c.BlockPublicPolicy) && aws.ToBool(c.RestrictPublicBuckets)
}

func putPolicy(ctx context.Context, s3c *s3.Client, bucket, pol string) error {
	if _, err := s3c.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String(bucket), Policy: aws.String(pol)}); err != nil {
		return fmt.Errorf("setting the policy of %s: %w", bucket, err)
	}
	return nil
}

// FleetJSON is fleet report --json.
type FleetJSON struct {
	Reports []fleet.Report `json:"reports"`
	// Usage is each setup's daily usage of this month, keyed by account/id.json, when it sends one.
	Usage map[string]*usage.FleetUsage `json:"usage,omitempty"`
	// AccountNames are the accounts' names in AWS Organizations, when the profile may list them.
	AccountNames map[string]string `json:"account_names,omitempty"`
	Problems     []string          `json:"problems,omitempty"`
}

func (a *App) fleetReportCmd() *cobra.Command {
	var bucket, region, by, product, month, format, group string
	var months int
	var ids, accounts []string
	var sortBy string
	var all bool
	cmd := &cobra.Command{
		Use:   "report",
		Short: "Show the latest report of every setup",
		Long: `fleet report reads the central report bucket and shows one line per setup (account and id):
its products, users (onboarded, set up, paused), this month's spend, when it last reported and
whether it is still installed, then the installed setups' users and spend per product. Setups report on every apply and daily at 07:00 UTC; spend lags up to a day.

--by user lists the users of the installed setups in the --account accounts (required: one
account's users at a time, not the whole fleet's; a setup's admin needs none): one line per user with id, email, product, kind,
set up and paused. It takes --id and --product to narrow it. A setup with include_emails: false, or
on an older bedrock-admin without include_emails: true, sends counts only; a line says which.
ACTIVE is the users who spent at least $0.01 this month, of those onboarded, from the setup's daily
usage file ("-" when the setup doesn't send one yet). SPEND is that file's tracked spend of the
setup's own personal roles; without the file, or when its cost export is more than 2 days older
than the report, it's the users' budgets' spend, which counts a person
in two setups of one account in both.

--by product sums the setups' daily usage per product (each team's active users and spend), --by
day per day and --by month per month (the last --months, 6 by default), with a bar. They take
--product to keep one product and --month for an earlier month (with --by month: the last one).
They count every setup that sent daily usage that month, also uninstalled ones.

--account and --id keep only the setups in that account or with that id, in every view; repeat
them for more. With both, a setup must match both. In text, the setup and user tables leave out a
column a filter fixes to one value: ACCOUNT and NAME with one --account, ID with one --id, PRODUCT
with --by user --product. csv and markdown keep every column, as they are read without the command.

--sort orders the setups (by setup only), highest first: spend (the default), set-up or
onboarded. Ties are ordered by account and id.

Uninstalled and moved setups are shown until the end of the month they last reported; --all shows
them later too (by setup only). The other views always count them for the months they sent.

--format csv or markdown prints the same view to share: plain numbers, no bars, ACTIVE split into
ACTIVE and ONBOARDED, a PARTIAL column instead of *, and no users' emails (so not with --by user). csv is the main table only, for
spreadsheets; markdown adds the title, the product totals and the notes, for wikis and chat.
--json prints the full reports, with users' emails for setups that send them, and the daily usage.

--by group (central admin) shows one line per fleet group: members, installed setups, onboarded,
active users and this month's spend. A setup in two groups counts in both. For a group admin, it
shows their saved groups.

Who reads what: the central admin (the profile owns the bucket) reads every setup; without
--bucket it reads the bucket fleet init tagged. --group <name> shows what that group's readers see.
A group admin, after fleet group use, reads their default group through its access point; --group
picks another saved group. A setup's admin passes --bucket and reads only their own account's
setups (with --by user, --account is not needed). Readers see users' emails in their scope where
the setup sends them.`,
		Example: `  bedrock-admin fleet report
  bedrock-admin fleet report --by user --account 111122223333
  bedrock-admin fleet report --by product
  bedrock-admin fleet report --by day --product rancher
  bedrock-admin fleet report --by product --month 2026-04
  bedrock-admin fleet report --by month --months 12 --product rancher
  bedrock-admin fleet report --by product --format markdown > usage.md
  bedrock-admin fleet report --format csv > setups.csv
  bedrock-admin fleet report --id mlm1 --id mlm2 --by day
  bedrock-admin fleet report --account 111122223333 --by month
  bedrock-admin fleet report --sort onboarded
  bedrock-admin fleet report --by group
  bedrock-admin fleet report --group team-a --by product
  bedrock-admin fleet report --bucket bedrock-reports-999988887777 --region eu-west-1`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			now := a.Now().UTC()
			switch format {
			case "text", "csv", "markdown":
			default:
				return fmt.Errorf("--format must be text, csv or markdown (got %q)", format)
			}
			if format != "text" && a.JSON {
				return errors.New("--format and --json can't be used together")
			}
			a.fleetFormat = format
			if err := checkFleetUsageFlags(by, product, month, months, cmd.Flags().Changed("months"), now); err != nil {
				return err
			}
			if cmd.Flags().Changed("sort") && by != "setup" {
				return errors.New("--sort works only with --by setup")
			}
			if all && by != "setup" {
				return errors.New("--all works only with --by setup")
			}
			if by == "user" && len(accounts) == 0 && bucket == "" {
				// With --bucket, a setup's admin who may read only their account's setups needs none.
				return errors.New("--by user needs --account: it lists one account's users at a time")
			}
			if by == "group" && group != "" {
				return errors.New("--by group shows every group: leave out --group")
			}
			if by == "user" && format != "text" {
				return errors.New("--by user can't be used with --format: it lists users' emails, and shared views hold none")
			}
			if err := fleet.SortReports(nil, sortBy); err != nil {
				return err
			}
			if month == "" {
				month = now.Format("2006-01")
			}
			c, err := a.fleetClients(ctx, region)
			if err != nil {
				return err
			}
			if by == "group" {
				a.fleetPinned = nil
				return a.fleetReportByGroup(ctx, c, bucket, region, accounts, ids, now)
			}
			src, err := a.fleetSource(ctx, c, bucket, region, group)
			if err != nil {
				return err
			}
			if by == "user" && len(accounts) == 0 {
				if src.Own == "" {
					return errors.New("--by user needs --account: it lists one account's users at a time")
				}
				accounts = []string{src.Own}
			}
			a.fleetPinned = pinnedColumns(by, accounts, ids, product)
			s3c, bucketName := src.S3, src.Bucket
			reports, problems, err := fleet.ReadScope(ctx, s3c, bucketName, src.Scope)
			if err != nil {
				return err
			}
			if src.Group != nil {
				reports = src.Group.Keep(reports)
			}
			if reports, err = fleet.Filter(reports, accounts, ids); err != nil {
				return err
			}
			if by == "month" {
				byMonth := map[string]map[string]*usage.FleetUsage{}
				for _, m := range fleet.LastMonths(month, months) {
					if byMonth[m], err = fleet.ReadUsage(ctx, s3c, bucketName, m, reports); err != nil {
						return err
					}
				}
				defer func() {
					for _, p := range problems {
						_, _ = fmt.Fprintf(a.Err, "warning: %s\n", p)
					}
				}()
				return writeFleetMonths(a, product, fleet.LastMonths(month, months), reports, byMonth, now)
			}
			if by == "user" {
				defer func() {
					for _, p := range problems {
						_, _ = fmt.Fprintf(a.Err, "warning: %s\n", p)
					}
				}()
				return writeFleetByUser(a, reports, product, accountNames(ctx, c))
			}
			us, err := fleet.ReadUsage(ctx, s3c, bucketName, month, reports)
			if err != nil {
				return err
			}
			if by != "setup" {
				defer func() {
					for _, p := range problems {
						_, _ = fmt.Fprintf(a.Err, "warning: %s\n", p)
					}
				}()
				return writeFleetUsage(a, by, product, month, reports, us, now)
			}
			if !all {
				reports, a.fleetHidden = fleet.HideRemoved(reports, month)
			}
			fleet.UseTrackedSpend(reports, us)
			_ = fleet.SortReports(reports, sortBy)
			names := accountNames(ctx, c)
			if a.JSON {
				if reports == nil {
					reports = []fleet.Report{}
				}
				enc := json.NewEncoder(a.Out)
				enc.SetIndent("", "  ")
				return enc.Encode(FleetJSON{Reports: reports, Usage: us, AccountNames: names, Problems: problems})
			}
			defer func() {
				for _, p := range problems {
					_, _ = fmt.Fprintf(a.Err, "warning: %s\n", p)
				}
			}()
			return writeFleet(a, reports, us, names, now)
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&bucket, "bucket", "", "name of the central report bucket (default: the one fleet init tagged)")
	fl.StringVar(&region, "region", "", "region of the bucket (default: the bucket's own)")
	fl.StringVar(&by, "by", "setup", "setup, product, day, month, user or group")
	fl.StringVar(&group, "group", "", "only this fleet group's setups: as its readers see them (central admin), or a group saved with fleet group use")
	fl.StringVar(&product, "product", "", "with --by product, day, month or user: only this product")
	fl.StringVar(&month, "month", "", "with --by product, day or month: this month (YYYY-MM) instead of the current one (with --by month: the last month)")
	fl.StringSliceVar(&accounts, "account", nil, "only the setups in this AWS account; repeat for more (required with --by user)")
	fl.StringSliceVar(&ids, "id", nil, "only the setups with this id; repeat for more")
	fl.StringVar(&sortBy, "sort", "spend", "with --by setup: spend, set-up or onboarded (highest first)")
	fl.BoolVar(&all, "all", false, "with --by setup: also uninstalled and moved setups from earlier months")
	fl.IntVar(&months, "months", 6, "with --by month: how many months, up to 24")
	fl.StringVar(&format, "format", "text", "text, csv or markdown (to share: plain numbers, no emails)")
	_ = cmd.RegisterFlagCompletionFunc("group", a.completeGroups)
	return cmd
}

// accountNames maps account IDs to their names in AWS Organizations. Listing accounts needs the
// management account or a delegated administrator; without that it returns nil.
func accountNames(ctx context.Context, c *awsx.Clients) map[string]string {
	names := map[string]string{}
	pg := organizations.NewListAccountsPaginator(organizations.NewFromConfig(c.Cfg), &organizations.ListAccountsInput{})
	for pg.HasMorePages() {
		page, err := pg.NextPage(ctx)
		if err != nil {
			return nil
		}
		for _, acc := range page.Accounts {
			if acc.Id != nil && acc.Name != nil {
				names[*acc.Id] = *acc.Name
			}
		}
	}
	if len(names) == 0 {
		return nil
	}
	return names
}

// writeFleet prints one line per setup, then the installed setups' totals by product and overall.
// us is this month's daily usage, for ACTIVE; names are the accounts' names, if known.
func writeFleet(a *App, reports []fleet.Report, us map[string]*usage.FleetUsage, names map[string]string, now time.Time) error {
	if len(reports) == 0 {
		if a.fleetFormat == "csv" {
			return nil
		}
		if a.fleetHidden > 0 {
			a.printf("No installed setups. %s\n", hiddenNote(a.fleetHidden))
			return nil
		}
		a.printf("No reports yet.\n")
		return nil
	}
	month := now.UTC().Format("2006-01")
	header := []string{"ACCOUNT", "ID", "REGION", "VERSION", "PRODUCTS", "ONBOARDED", "SET UP", "PAUSED", "ACTIVE", "SPEND (USD)", "MONTH", "REPORTED", "STATUS"}
	if len(names) > 0 {
		header = append([]string{"NAME"}, header...)
	}
	var rows, shareRows [][]string
	var total fleet.Counts
	var spend float64
	setups := 0
	type productTotal struct {
		setups int
		users  fleet.Counts
		spend  float64
	}
	byProduct := map[string]*productTotal{}
	known := false
	for _, r := range reports {
		products := reportProducts(r)
		pnames := make([]string, 0, len(products))
		if r.Product != "" {
			pnames = append(pnames, r.Product)
		}
		for _, p := range products {
			if p.Product != r.Product && p.Product != noProduct {
				pnames = append(pnames, p.Product)
			}
		}
		list := strings.Join(pnames, ", ")
		if list == "" {
			list = noProduct
		}
		active, shareActive := "-", ""
		if u := us[fleet.Key(r.Account, r.ID)]; u != nil && u.Month == month {
			n, of := 0, 0
			for _, p := range u.Products {
				n += p.ActiveUsers
				of += p.Onboarded
			}
			active, shareActive = fmt.Sprintf("%d/%d", n, of), fmt.Sprint(n)
		}
		row := []string{r.Account, r.ID, r.Region, r.Version, list, fmt.Sprint(r.Users.Onboarded), fmt.Sprint(r.Users.SetUp),
			fmt.Sprint(r.Users.Paused), active, usd(r.SpendUSD), r.Month, ago(now, r.ReportedAt), reportStatus(r)}
		shareRow := slices.Clone(row)
		shareRow[8] = shareActive
		shareRow[11] = r.ReportedAt.UTC().Format("2006-01-02 15:04")
		if len(names) > 0 {
			n := names[r.Account]
			if n == "" {
				n = "-"
			}
			row = append([]string{n}, row...)
			shareRow = append([]string{n}, shareRow...)
		}
		rows, shareRows = append(rows, row), append(shareRows, shareRow)
		if r.Status != fleet.StatusActive {
			continue
		}
		setups++
		total = addCounts(total, r.Users)
		if r.Month == month {
			spend += r.SpendUSD
		}
		for _, p := range products {
			known = known || p.Product != noProduct
			t := byProduct[p.Product]
			if t == nil {
				t = &productTotal{}
				byProduct[p.Product] = t
			}
			t.setups++
			t.users = addCounts(t.users, p.Users)
			if r.Month == month {
				t.spend += p.SpendUSD
			}
		}
	}
	var productRows [][]string
	if known {
		pnames := make([]string, 0, len(byProduct))
		for p := range byProduct {
			pnames = append(pnames, p)
		}
		sort.Slice(pnames, func(i, j int) bool {
			if byProduct[pnames[i]].spend != byProduct[pnames[j]].spend {
				return byProduct[pnames[i]].spend > byProduct[pnames[j]].spend
			}
			return pnames[i] < pnames[j]
		})
		for _, p := range pnames {
			t := byProduct[p]
			productRows = append(productRows, []string{p, fmt.Sprint(t.setups), fmt.Sprint(t.users.Onboarded), fmt.Sprint(t.users.SetUp),
				fmt.Sprint(t.users.Paused), usd(t.spend)})
		}
	}
	productHeader := []string{"PRODUCT", "SETUPS", "ONBOARDED", "SET UP", "PAUSED", "SPEND (USD)"}
	summary := fmt.Sprintf("%d installed setups: %s; $%.2f this month.", setups, total.Text(), spend)
	var budgetIDs []string
	for _, r := range reports {
		if r.Status == fleet.StatusActive && r.Month == month && r.SpendFrom == "" {
			budgetIDs = append(budgetIDs, r.Account+"/"+r.ID)
		}
	}
	spendNote := "SPEND: tracked spend of the setup's personal roles, from its daily usage."
	if len(budgetIDs) > 0 {
		spendNote += fmt.Sprintf(" Without current daily usage (%s) it's the users' budgets, which count a person in two setups of one account in both.",
			strings.Join(budgetIDs, ", "))
	}
	if a.sharing() {
		tables := []shareTable{{Header: header, Rows: shareRows}}
		if known {
			tables = append(tables, shareTable{Title: "Installed setups by product", Header: productHeader, Rows: productRows})
		}
		notes := []string{summary, "SPEND is for MONTH, the month of the last report; REPORTED is in UTC."}
		if len(us) > 0 {
			notes = append(notes, "ACTIVE: users who spent at least $0.01 this month; empty when the setup sends no daily usage yet.")
		}
		notes = append(notes, spendNote)
		if a.fleetHidden > 0 {
			notes = append(notes, hiddenNote(a.fleetHidden))
		}
		return a.writeShare("Fleet report, "+now.UTC().Format("January 2, 2006"), tables, notes)
	}
	header, rows = unpinned(a, header, rows)
	writeTabs(a, header, rows)
	if known {
		a.printf("\n")
		writeTabs(a, productHeader, productRows)
	}
	a.printf("\n%s\n", summary)
	if len(us) > 0 {
		a.printf("ACTIVE: users who spent at least $0.01 this month, of those onboarded; - when the setup sends no daily usage yet.\n")
	}
	a.printf("%s\n", spendNote)
	if a.fleetHidden > 0 {
		a.printf("%s\n", hiddenNote(a.fleetHidden))
	}
	writeOldDefaultProduct(a, reports)
	return nil
}

// noPeopleWhy is why a report with users lists none.
func noPeopleWhy(r fleet.Report) string {
	if r.IncludeEmails == nil {
		return fmt.Sprintf("bedrock-admin %s sends counts only; upgrade it and apply", r.Version)
	}
	return "it has include_emails: false"
}

func sortedPeople(ps []fleet.Person) []fleet.Person {
	out := slices.Clone(ps)
	sort.Slice(out, func(i, j int) bool { return out[i].Email < out[j].Email })
	return out
}

// FleetUserJSON is one user of fleet report --by user --json.
type FleetUserJSON struct {
	Account string `json:"account"`
	Name    string `json:"account_name,omitempty"`
	ID      string `json:"id"`
	fleet.Person
}

// FleetUsersJSON is fleet report --by user --json.
type FleetUsersJSON struct {
	Users []FleetUserJSON `json:"users"`
	// NotListed are the installed setups with users that send counts only, and why.
	NotListed []string `json:"not_listed,omitempty"`
}

// writeFleetByUser prints one line per user of the installed setups, by account, id and email.
func writeFleetByUser(a *App, reports []fleet.Report, product string, names map[string]string) error {
	out := FleetUsersJSON{Users: []FleetUserJSON{}}
	reports = slices.Clone(reports)
	sort.SliceStable(reports, func(i, j int) bool {
		if reports[i].Account != reports[j].Account {
			return reports[i].Account < reports[j].Account
		}
		return reports[i].ID < reports[j].ID
	})
	for _, r := range reports {
		if r.Status != fleet.StatusActive || r.Users.Onboarded == 0 {
			continue
		}
		if len(r.People) == 0 {
			if product == "" || slices.ContainsFunc(reportProducts(r), func(p fleet.ProductSummary) bool { return p.Product == product }) {
				out.NotListed = append(out.NotListed, fmt.Sprintf("%s/%s: %d onboarded, not listed (%s)", r.Account, r.ID, r.Users.Onboarded, noPeopleWhy(r)))
			}
			continue
		}
		for _, p := range sortedPeople(r.People) {
			if product == "" || p.Product == product {
				out.Users = append(out.Users, FleetUserJSON{Account: r.Account, Name: names[r.Account], ID: r.ID, Person: p})
			}
		}
	}
	if a.JSON {
		enc := json.NewEncoder(a.Out)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	if len(out.Users) == 0 && len(out.NotListed) == 0 {
		a.printf("No users.\n")
		return nil
	}
	header := []string{"ACCOUNT", "ID", "EMAIL", "PRODUCT", "KIND", "SET UP", "PAUSED"}
	if len(names) > 0 {
		header = append([]string{"NAME"}, header...)
	}
	rows := make([][]string, len(out.Users))
	for i, u := range out.Users {
		product := u.Product
		if product == "" {
			product = noProduct
		}
		rows[i] = []string{u.Account, u.ID, u.Email, product, u.Kind, yesNo(u.SetUp), yesNo(u.Paused)}
		if len(names) > 0 {
			n := u.Name
			if n == "" {
				n = "-"
			}
			rows[i] = append([]string{n}, rows[i]...)
		}
	}
	if len(rows) > 0 {
		header, rows = unpinned(a, header, rows)
		writeTabs(a, header, rows)
		a.printf("\n%s.\n", countUsers(len(rows)))
	}
	for _, n := range out.NotListed {
		a.printf("%s.\n", n)
	}
	return nil
}

// pinnedColumns are the columns of the --by setup or user table that the filters fix to one value.
func pinnedColumns(by string, accounts, ids []string, product string) []string {
	var cols []string
	if len(accounts) == 1 {
		cols = append(cols, "ACCOUNT", "NAME")
	}
	if len(ids) == 1 {
		cols = append(cols, "ID")
	}
	if product != "" && by == "user" {
		cols = append(cols, "PRODUCT")
	}
	return cols
}

// unpinned leaves out of a text table the columns in a.fleetPinned.
func unpinned(a *App, header []string, rows [][]string) ([]string, [][]string) {
	var keep []int
	for i, h := range header {
		if !slices.Contains(a.fleetPinned, h) {
			keep = append(keep, i)
		}
	}
	if len(keep) == len(header) {
		return header, rows
	}
	pick := func(r []string) []string {
		out := make([]string, len(keep))
		for i, k := range keep {
			out[i] = r[k]
		}
		return out
	}
	outRows := make([][]string, len(rows))
	for i, r := range rows {
		outRows[i] = pick(r)
	}
	return pick(header), outRows
}

func countUsers(n int) string {
	if n == 1 {
		return "1 user"
	}
	return fmt.Sprintf("%d users", n)
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// writeTabs prints a table aligned with a tabwriter.
func writeTabs(a *App, header []string, rows [][]string) {
	w := tabwriter.NewWriter(a.Out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, strings.Join(header, "\t"))
	for _, r := range rows {
		_, _ = fmt.Fprintln(w, strings.Join(r, "\t"))
	}
	_ = w.Flush()
}

// writeOldDefaultProduct notes the setups whose users have product bedrock, the old default of
// configure, which names no team.
func writeOldDefaultProduct(a *App, reports []fleet.Report) {
	var setups []string
	for _, r := range reports {
		for _, p := range reportProducts(r) {
			if p.Product == account.OldDefaultProduct {
				setups = append(setups, r.Account+"/"+r.ID)
				break
			}
		}
	}
	if len(setups) > 0 {
		a.printf("Product %s is the old default and names no team: set product in the file of %s, then apply.\n",
			account.OldDefaultProduct, strings.Join(setups, ", "))
	}
}

// noProduct stands for the product of a report from a version that didn't send it.
const noProduct = "-"

// reportProducts is the report's product split; a report from an older version counts as one
// product: its default, or noProduct.
func reportProducts(r fleet.Report) []fleet.ProductSummary {
	if len(r.Products) > 0 {
		return r.Products
	}
	p := r.Product
	if p == "" {
		p = noProduct
	}
	return []fleet.ProductSummary{{Product: p, Users: r.Users, SpendUSD: r.SpendUSD}}
}

func addCounts(a, b fleet.Counts) fleet.Counts {
	return fleet.Counts{Onboarded: a.Onboarded + b.Onboarded, SetUp: a.SetUp + b.SetUp, Paused: a.Paused + b.Paused,
		IAMUsers: a.IAMUsers + b.IAMUsers}
}

// ago is how long before now t was, in a short form.
func ago(now, t time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

// reportStatus is the STATUS column: the status, and the new id of a moved setup.
func reportStatus(r fleet.Report) string {
	if r.Status == fleet.StatusMoved && r.MovedTo != "" {
		return "moved to " + r.MovedTo
	}
	return r.Status
}

// hiddenNote says how many removed setups fleet report left out.
func hiddenNote(n int) string {
	return fmt.Sprintf("%d uninstalled or moved setups from earlier months are hidden; --all shows them.", n)
}
