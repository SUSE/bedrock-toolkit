package admincli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3control"
	s3ctypes "github.com/aws/aws-sdk-go-v2/service/s3control/types"
	"github.com/spf13/cobra"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/cli"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

func (a *App) fleetGroupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "group",
		Short: "Groups of setups whose admins may read their reports",
		Long: `A fleet group is a set of setups (whole accounts, or account/id) whose reports its readers may
read, without access to the setups' accounts: the admin of a team of setups sees their team's
reports, the central admin sees every report.

The central admin (the profile of the report bucket's account) manages groups:

  bedrock-admin fleet group add <group>      create a group, or add members, readers and IdP groups
  bedrock-admin fleet group remove <group>   delete a group, or remove members, readers or IdP groups
  bedrock-admin fleet group list             the bucket's groups
  bedrock-admin fleet group show <group>     one group, and the command its readers run

A group is a file in the bucket, _groups/<group>.json, and an S3 access point, bedrock-<group>,
whose policy lets its readers (IAM role or user ARNs) read its members' reports and nothing else.

A group's admin (a reader) runs, once:

  bedrock-admin fleet group use <access point ARN>

which checks they may read it and saves it, so plain fleet report shows their group. fleet group
list then shows the groups they saved and whether they may still read them.`,
	}
	cmd.AddCommand(a.fleetGroupAddCmd(), a.fleetGroupRemoveCmd(), a.fleetGroupListCmd(), a.fleetGroupShowCmd(), a.fleetGroupUseCmd())
	return cmd
}

// accessPointAPI is the part of S3 Control the fleet groups use.
type accessPointAPI interface {
	GetAccessPoint(context.Context, *s3control.GetAccessPointInput, ...func(*s3control.Options)) (*s3control.GetAccessPointOutput, error)
	CreateAccessPoint(context.Context, *s3control.CreateAccessPointInput, ...func(*s3control.Options)) (*s3control.CreateAccessPointOutput, error)
	DeleteAccessPoint(context.Context, *s3control.DeleteAccessPointInput, ...func(*s3control.Options)) (*s3control.DeleteAccessPointOutput, error)
	GetAccessPointPolicy(context.Context, *s3control.GetAccessPointPolicyInput, ...func(*s3control.Options)) (*s3control.GetAccessPointPolicyOutput, error)
	PutAccessPointPolicy(context.Context, *s3control.PutAccessPointPolicyInput, ...func(*s3control.Options)) (*s3control.PutAccessPointPolicyOutput, error)
	DeleteAccessPointPolicy(context.Context, *s3control.DeleteAccessPointPolicyInput, ...func(*s3control.Options)) (*s3control.DeleteAccessPointPolicyOutput, error)
	ListAccessPoints(context.Context, *s3control.ListAccessPointsInput, ...func(*s3control.Options)) (*s3control.ListAccessPointsOutput, error)
}

// groupStore is the part of S3 the group files use.
type groupStore interface {
	fleet.Reader
	fleet.Putter
	DeleteObject(context.Context, *s3.DeleteObjectInput, ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
}

func accessPoints(c *awsx.Clients, region string) accessPointAPI {
	return s3control.NewFromConfig(c.Cfg, func(o *s3control.Options) { o.Region = region })
}

// ownerBucket connects to the report bucket's account; the bucket must exist.
func (a *App) ownerBucket(ctx context.Context, bucket, region string) (*awsx.Clients, reportBucket, error) {
	c, err := a.fleetClients(ctx, region)
	if err != nil {
		return nil, reportBucket{}, err
	}
	rb, exists, err := a.fleetBucket(ctx, c, bucket, region, false)
	if err != nil {
		return nil, rb, err
	}
	if !exists {
		return nil, rb, fmt.Errorf("bucket %s doesn't exist; create it with fleet init", rb.Name)
	}
	return c, rb, nil
}

// checkDelegation fails unless the bucket's policy lets its access points decide who reads.
func checkDelegation(ctx context.Context, s3c *s3.Client, bucket string) error {
	p, err := s3c.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: aws.String(bucket)})
	if err != nil && !awsx.IsNotFound(err) {
		return fmt.Errorf("reading the policy of %s: %w", bucket, err)
	}
	if err == nil && hasStatement(aws.ToString(p.Policy), policy.DelegateToAccessPointsSid) {
		return nil
	}
	return fmt.Errorf("the policy of bucket %s doesn't let fleet groups read yet: run bedrock-admin fleet init first", bucket)
}

func hasStatement(doc, sid string) bool {
	var d struct {
		Statement []struct{ Sid string }
	}
	if json.Unmarshal([]byte(doc), &d) != nil {
		return false
	}
	return slices.ContainsFunc(d.Statement, func(s struct{ Sid string }) bool { return s.Sid == sid })
}

// readGroupIfAny reads a group of the bucket; nil when it doesn't exist.
func readGroupIfAny(ctx context.Context, r fleet.Reader, bucket, name string) (*fleet.Group, error) {
	g, err := fleet.ReadGroup(ctx, r, bucket, name)
	if awsx.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading group %s: %w", name, err)
	}
	return &g, nil
}

// applyPlan renders p, asks unless --yes, and applies it. It returns whether it changed anything;
// with --dry-run and changes it returns cli.Exit(cli.Problem).
func (a *App) applyPlan(ctx context.Context, p *plan.Plan, command string) (bool, error) {
	if a.JSON {
		if err := plan.RenderJSON(a.Out, p); err != nil {
			return false, err
		}
	} else {
		plan.Render(a.Out, p, a.Quiet)
	}
	if a.DryRun {
		if p.Changes() > 0 {
			return false, cli.Exit(cli.Problem)
		}
		return false, nil
	}
	if p.Changes() == 0 {
		return false, nil
	}
	if !a.Yes {
		if !cli.IsTerminal(a.In) {
			return false, fmt.Errorf("%s needs --yes when not run from a terminal", command)
		}
		ok, err := cli.NewPrompter(a.In, a.Err).Confirm("Make these changes?")
		if err != nil {
			return false, err
		}
		if !ok {
			return false, errors.New("cancelled")
		}
	}
	for _, it := range p.Items {
		if it.Apply == nil {
			continue
		}
		a.info("- %s\n", it.Target)
		if err := it.Apply(ctx); err != nil {
			return true, err
		}
	}
	return true, nil
}

// groupItems is the plan that makes group name match want (nil: delete it), given its current
// file (nil: none).
func groupItems(ctx context.Context, ap accessPointAPI, store groupStore, account, bucket, name string,
	old, want *fleet.Group, now func() time.Time) ([]*plan.Item, error) {
	target := "group file s3://" + bucket + "/" + fleet.GroupKey(name)
	var items []*plan.Item
	f := &plan.Item{Section: "groups", Target: target, Op: plan.OK}
	switch {
	case want == nil && old != nil:
		f.Op, f.Details = plan.Delete, []string{"delete"}
		f.Apply = func(ctx context.Context) error {
			if _, err := store.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(fleet.GroupKey(name))}); err != nil {
				return fmt.Errorf("deleting %s: %w", target, err)
			}
			return nil
		}
	case want != nil && old == nil:
		f.Op, f.Details = plan.Create, groupDiff(&fleet.Group{}, want)
	case want != nil && len(groupDiff(old, want)) > 0:
		f.Op, f.Details = plan.Update, groupDiff(old, want)
	}
	if want != nil && f.Op.Pending() {
		g := *want
		f.Apply = func(ctx context.Context) error {
			g.Schema, g.UpdatedAt = 1, now().UTC()
			return fleet.PutGroup(ctx, store, bucket, g)
		}
	}
	pol := ""
	if want != nil {
		pol = want.AccessPointPolicy()
	}
	apItems, err := accessPointItems(ctx, ap, account, bucket, fleet.AccessPointName(name), pol, want == nil)
	if err != nil {
		return nil, err
	}
	if want == nil {
		// Remove the access point first: then nobody reads through it while the file goes.
		return append(apItems, f), nil
	}
	items = append(items, f)
	return append(items, apItems...), nil
}

// groupDiff lists what changes from old to want, one line per list.
func groupDiff(old, want *fleet.Group) []string {
	var out []string
	add := func(label string, from, to []string) {
		var added, removed []string
		for _, s := range to {
			if !slices.Contains(from, s) {
				added = append(added, s)
			}
		}
		for _, s := range from {
			if !slices.Contains(to, s) {
				removed = append(removed, s)
			}
		}
		if len(added) > 0 {
			out = append(out, label+": add "+strings.Join(added, ", "))
		}
		if len(removed) > 0 {
			out = append(out, label+": remove "+strings.Join(removed, ", "))
		}
	}
	add("members", old.Members, want.Members)
	add("readers", old.Readers, want.Readers)
	add("IdP groups", old.IdPGroups, want.IdPGroups)
	if old.AccessPoint != want.AccessPoint {
		out = append(out, "access point "+want.AccessPoint)
	}
	return out
}

// accessPointItems is the plan for access point name of bucket with policy pol ("" for none), or
// for deleting it.
func accessPointItems(ctx context.Context, ap accessPointAPI, account, bucket, name, pol string, remove bool) ([]*plan.Item, error) {
	target := "access point " + name
	got, err := ap.GetAccessPoint(ctx, &s3control.GetAccessPointInput{AccountId: aws.String(account), Name: aws.String(name)})
	if err != nil && !awsx.IsNotFound(err) {
		return nil, fmt.Errorf("reading %s: %w", target, err)
	}
	exists := err == nil
	if exists && aws.ToString(got.Bucket) != bucket {
		return nil, fmt.Errorf("%s is on bucket %s, not %s: delete it, or name the group differently", target, aws.ToString(got.Bucket), bucket)
	}
	if remove {
		if !exists {
			return nil, nil
		}
		return []*plan.Item{{Section: "groups", Target: target, Op: plan.Delete, Details: []string{"delete, with its policy"},
			Apply: func(ctx context.Context) error {
				if _, err := ap.DeleteAccessPoint(ctx, &s3control.DeleteAccessPointInput{AccountId: aws.String(account), Name: aws.String(name)}); err != nil {
					return fmt.Errorf("deleting %s: %w", target, err)
				}
				return nil
			}}}, nil
	}
	a := &plan.Item{Section: "groups", Target: target, Op: plan.OK}
	p := &plan.Item{Section: "groups", Target: "policy of " + name, Op: plan.OK}
	cur := ""
	if !exists {
		a.Op, a.Details = plan.Create, []string{"on bucket " + bucket + ", public access blocked"}
		a.Apply = func(ctx context.Context) error {
			if _, err := ap.CreateAccessPoint(ctx, &s3control.CreateAccessPointInput{AccountId: aws.String(account), Name: aws.String(name),
				Bucket: aws.String(bucket), PublicAccessBlockConfiguration: &s3ctypes.PublicAccessBlockConfiguration{
					BlockPublicAcls: aws.Bool(true), IgnorePublicAcls: aws.Bool(true), BlockPublicPolicy: aws.Bool(true), RestrictPublicBuckets: aws.Bool(true)}}); err != nil {
				return fmt.Errorf("creating %s: %w", target, err)
			}
			return nil
		}
	} else {
		out, err := ap.GetAccessPointPolicy(ctx, &s3control.GetAccessPointPolicyInput{AccountId: aws.String(account), Name: aws.String(name)})
		switch {
		case awsx.IsNotFound(err):
		case err != nil:
			return nil, fmt.Errorf("reading the policy of %s: %w", target, err)
		default:
			cur = aws.ToString(out.Policy)
		}
	}
	put := func(ctx context.Context) error {
		if _, err := ap.PutAccessPointPolicy(ctx, &s3control.PutAccessPointPolicyInput{AccountId: aws.String(account), Name: aws.String(name),
			Policy: aws.String(pol)}); err != nil {
			if awsx.ErrorCode(err) == "MalformedPolicy" && strings.Contains(awsx.ErrorMessage(err), "Invalid principal") {
				return fmt.Errorf("setting the policy of %s: a --reader doesn't exist, or IAM hasn't seen it yet (a role created in the last minute): check the ARNs and run the command again: %w", target, err)
			}
			return fmt.Errorf("setting the policy of %s: %w", target, err)
		}
		return nil
	}
	switch {
	case pol == "" && cur != "":
		p.Op, p.Details = plan.Delete, []string{"delete (the group has nothing to read)"}
		p.Apply = func(ctx context.Context) error {
			if _, err := ap.DeleteAccessPointPolicy(ctx, &s3control.DeleteAccessPointPolicyInput{AccountId: aws.String(account), Name: aws.String(name)}); err != nil {
				return fmt.Errorf("deleting the policy of %s: %w", target, err)
			}
			return nil
		}
	case pol != "" && cur == "":
		p.Op, p.Details, p.Apply = plan.Create, []string{"let the readers read the members' reports"}, put
	case pol != "" && !policy.Equal(cur, pol):
		p.Op, p.Details, p.Apply = plan.Update, []string{"replace (it differs from the group)"}, put
	}
	if pol == "" && cur == "" {
		return []*plan.Item{a}, nil
	}
	return []*plan.Item{a, p}, nil
}

// reconcileGroups is fleet init's plan for the bucket's groups: each group's access point and its
// policy match the group's file, and access points bedrock-* of the bucket without a group go.
// Files that aren't valid groups are left alone, with their access points, and returned as problems.
func reconcileGroups(ctx context.Context, ap accessPointAPI, store groupStore, account, region, bucket string,
	now func() time.Time) ([]*plan.Item, []string, error) {
	names, err := fleet.ListGroupNames(ctx, store, bucket)
	if err != nil {
		return nil, nil, err
	}
	var items []*plan.Item
	var problems []string
	for _, name := range names {
		g, err := fleet.ReadGroup(ctx, store, bucket, name)
		if err == nil {
			err = g.Check()
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v (left alone)", fleet.GroupKey(name), err))
			continue
		}
		want := g
		want.AccessPoint = policy.AccessPointARN(region, account, fleet.AccessPointName(name))
		want.Normalize()
		it, err := groupItems(ctx, ap, store, account, bucket, name, &g, &want, now)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, it...)
	}
	var token *string
	for {
		l, err := ap.ListAccessPoints(ctx, &s3control.ListAccessPointsInput{AccountId: aws.String(account), Bucket: aws.String(bucket), NextToken: token})
		if err != nil {
			return nil, nil, fmt.Errorf("listing the access points of %s: %w", bucket, err)
		}
		for _, p := range l.AccessPointList {
			n := aws.ToString(p.Name)
			group, ok := strings.CutPrefix(n, fleet.AccessPointPrefix)
			if !ok || slices.Contains(names, group) {
				continue
			}
			del, err := accessPointItems(ctx, ap, account, bucket, n, "", true)
			if err != nil {
				return nil, nil, err
			}
			for _, d := range del {
				d.Details = []string{"delete: no group " + group + " in " + fleet.GroupsPrefix}
			}
			items = append(items, del...)
		}
		if l.NextToken == nil {
			break
		}
		token = l.NextToken
	}
	return items, problems, nil
}

func (a *App) fleetGroupAddCmd() *cobra.Command {
	var bucket, region string
	var members, readers, idps []string
	cmd := &cobra.Command{
		Use:   "add <group>",
		Short: "Create a fleet group, or add members, readers and IdP groups to it",
		Long: `fleet group add creates the group, or adds to it: --member (an account ID for every setup of the
account, or account/id for one setup), --reader (the ARN of an IAM role or user that may read the
group: its admin; it may be in another account) and --idp-group (a group of your identity provider
whose people may read it in the fleet web app, later). Repeat them for more.

It writes _groups/<group>.json to the report bucket and creates the access point bedrock-<group>,
whose policy lets the readers read the members' reports. It then prints the command the readers
run. Readers also need IAM rights on the access point in their own account (shown). They read the
reports as sent, with users' emails where a setup sends them (include_emails).

It needs a bucket that fleet init has set up for groups. It asks before changing anything unless
--yes is given; --dry-run only shows what it would do.`,
		Example: `  bedrock-admin fleet group add team-a --member 111122223333 --member 444455556666/mlm1 \
    --reader arn:aws:iam::444455556666:role/team-a-admin
  bedrock-admin fleet group add team-a --idp-group bedrock-team-a`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			name := args[0]
			if err := fleet.CheckGroupName(name); err != nil {
				return err
			}
			if len(members)+len(readers)+len(idps) == 0 {
				return errors.New("pass --member, --reader or --idp-group")
			}
			add := fleet.Group{Name: name, Members: members, Readers: readers, IdPGroups: idps}
			if err := add.Check(); err != nil {
				return err
			}
			c, rb, err := a.ownerBucket(ctx, bucket, region)
			if err != nil {
				return err
			}
			s3c := c.S3In(rb.Region)
			if err := checkDelegation(ctx, s3c, rb.Name); err != nil {
				return err
			}
			old, err := readGroupIfAny(ctx, s3c, rb.Name, name)
			if err != nil {
				return err
			}
			want := fleet.Group{Schema: 1, Name: name}
			if old != nil {
				want = *old
			}
			want.Members = append(slices.Clone(want.Members), members...)
			want.Readers = append(slices.Clone(want.Readers), readers...)
			want.IdPGroups = append(slices.Clone(want.IdPGroups), idps...)
			want.AccessPoint = policy.AccessPointARN(rb.Region, c.Account, fleet.AccessPointName(name))
			want.Normalize()
			if len(want.Members) == 0 {
				return fmt.Errorf("group %s has no members: pass --member", name)
			}
			items, err := groupItems(ctx, accessPoints(c, rb.Region), s3c, c.Account, rb.Name, name, old, &want, a.Now)
			if err != nil {
				return err
			}
			p := &plan.Plan{Header: fmt.Sprintf("Fleet group %s of s3://%s in %s (account %s)", name, rb.Name, rb.Region, c.Account), Items: items}
			if _, err := a.applyPlan(ctx, p, "fleet group add"); err != nil || a.DryRun || a.JSON {
				return err
			}
			a.printGroupUse(want)
			return nil
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&bucket, "bucket", "", "name of the central report bucket (default: the one fleet init tagged)")
	fl.StringVar(&region, "region", "", "region of the bucket (default: the bucket's own)")
	fl.StringSliceVar(&members, "member", nil, "account ID (all its setups) or account/id (one setup); repeat for more")
	fl.StringSliceVar(&readers, "reader", nil, "IAM role or user ARN that may read the group; repeat for more")
	fl.StringSliceVar(&idps, "idp-group", nil, "identity provider group that may read the group in the web app; repeat for more")
	return cmd
}

// printGroupUse prints what the group's readers do to read it.
func (a *App) printGroupUse(g fleet.Group) {
	if len(g.Readers) == 0 {
		a.info("\nGroup %s has no readers yet: add them with --reader.\n", g.Name)
		return
	}
	a.info("\nThe readers of group %s (%s) allow these in their IAM policy:\n\n"+
		"  s3:GetObject on %s/object/*\n  s3:ListBucket on %s\n\n"+
		"then run, once:\n\n  bedrock-admin fleet group use %s\n\n"+
		"and see the group with bedrock-admin fleet report.\n", g.Name, strings.Join(g.Readers, ", "), g.AccessPoint, g.AccessPoint, g.AccessPoint)
}

func (a *App) fleetGroupRemoveCmd() *cobra.Command {
	var bucket, region string
	var members, readers, idps []string
	cmd := &cobra.Command{
		Use:   "remove <group>",
		Short: "Delete a fleet group, or remove members, readers or IdP groups from it",
		Long: `fleet group remove without --member, --reader or --idp-group deletes the group: its access point
(so its readers can't read any more) and its file. With them, it removes just those from the group
and updates the access point's policy. The setups' reports stay. It asks before changing anything
unless --yes is given; --dry-run only shows what it would do.`,
		Example: `  bedrock-admin fleet group remove team-a --reader arn:aws:iam::444455556666:role/team-a-admin
  bedrock-admin fleet group remove team-a`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			name := args[0]
			if err := fleet.CheckGroupName(name); err != nil {
				return err
			}
			c, rb, err := a.ownerBucket(ctx, bucket, region)
			if err != nil {
				return err
			}
			s3c := c.S3In(rb.Region)
			old, err := readGroupIfAny(ctx, s3c, rb.Name, name)
			if err != nil {
				return err
			}
			var want *fleet.Group
			if len(members)+len(readers)+len(idps) > 0 {
				if old == nil {
					return fmt.Errorf("no group %s in s3://%s", name, rb.Name)
				}
				g := *old
				var missing []string
				drop := func(list, remove []string) []string {
					for _, r := range remove {
						if !slices.Contains(list, r) {
							missing = append(missing, r)
						}
					}
					return slices.DeleteFunc(slices.Clone(list), func(s string) bool { return slices.Contains(remove, s) })
				}
				g.Members, g.Readers, g.IdPGroups = drop(g.Members, members), drop(g.Readers, readers), drop(g.IdPGroups, idps)
				if len(missing) > 0 {
					return fmt.Errorf("group %s has no %s", name, strings.Join(missing, ", "))
				}
				if len(g.Members) == 0 {
					return fmt.Errorf("that leaves group %s without members: remove the group with bedrock-admin fleet group remove %s", name, name)
				}
				g.AccessPoint = policy.AccessPointARN(rb.Region, c.Account, fleet.AccessPointName(name))
				want = &g
			}
			items, err := groupItems(ctx, accessPoints(c, rb.Region), s3c, c.Account, rb.Name, name, old, want, a.Now)
			if err != nil {
				return err
			}
			if len(items) == 0 {
				return fmt.Errorf("no group %s in s3://%s", name, rb.Name)
			}
			p := &plan.Plan{Header: fmt.Sprintf("Fleet group %s of s3://%s in %s (account %s)", name, rb.Name, rb.Region, c.Account), Items: items}
			_, err = a.applyPlan(ctx, p, "fleet group remove")
			return err
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&bucket, "bucket", "", "name of the central report bucket (default: the one fleet init tagged)")
	fl.StringVar(&region, "region", "", "region of the bucket (default: the bucket's own)")
	fl.StringSliceVar(&members, "member", nil, "member to remove; repeat for more")
	fl.StringSliceVar(&readers, "reader", nil, "reader ARN to remove; repeat for more")
	fl.StringSliceVar(&idps, "idp-group", nil, "IdP group to remove; repeat for more")
	return cmd
}

// FleetGroupsJSON is fleet group list --json.
type FleetGroupsJSON struct {
	// Groups are the bucket's groups, for the central admin.
	Groups []fleet.Group `json:"groups,omitempty"`
	// Saved are the groups saved with fleet group use, for a group's admin.
	Saved    []SavedGroupJSON `json:"saved,omitempty"`
	Problems []string         `json:"problems,omitempty"`
}

// SavedGroupJSON is a saved group and whether the caller may still read it.
type SavedGroupJSON struct {
	savedGroup
	Default  bool   `json:"default"`
	Readable bool   `json:"readable"`
	Error    string `json:"error,omitempty"`
}

// bucketOwner finds the report bucket the profile's account owns: --bucket, or the tagged one.
// ok is false when the account has none, or may not list its buckets: the caller isn't the
// central admin.
func (a *App) bucketOwner(ctx context.Context, c *awsx.Clients, bucket, region string) (reportBucket, bool, error) {
	if bucket != "" {
		rb, exists, err := a.fleetBucket(ctx, c, bucket, region, false)
		if err != nil {
			return rb, false, err
		}
		if !exists {
			return rb, false, fmt.Errorf("bucket %s doesn't exist", bucket)
		}
		return rb, true, nil
	}
	found, err := findReportBuckets(ctx, c)
	if awsx.IsAccessDenied(err) || (err == nil && len(found) == 0) {
		return reportBucket{}, false, nil
	}
	if err != nil {
		return reportBucket{}, false, err
	}
	rb, err := pickReportBucket(found, c.Account)
	if err != nil {
		return rb, false, err
	}
	if region != "" && region != rb.Region {
		return rb, false, fmt.Errorf("bucket %s is in %s, not %s", rb.Name, rb.Region, region)
	}
	return rb, true, nil
}

func (a *App) fleetGroupListCmd() *cobra.Command {
	var bucket, region string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the fleet groups: the bucket's, or those you saved",
		Long: `For the central admin, fleet group list shows the report bucket's groups: members, readers, IdP
groups and access point. For anyone else (a group's admin), it shows the groups saved with fleet
group use, which one fleet report shows by default, and whether they may still read each.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			c, err := a.fleetClients(ctx, region)
			if err != nil {
				return err
			}
			rb, owner, err := a.bucketOwner(ctx, c, bucket, region)
			if err != nil {
				return err
			}
			if owner {
				groups, problems, err := fleet.ReadGroups(ctx, c.S3In(rb.Region), rb.Name)
				if err != nil {
					return err
				}
				defer a.warnAll(problems)
				if a.JSON {
					return a.writeJSON(FleetGroupsJSON{Groups: nonNil(groups), Problems: problems})
				}
				if len(groups) == 0 {
					a.printf("No groups in s3://%s: create one with bedrock-admin fleet group add.\n", rb.Name)
					return nil
				}
				rows := make([][]string, len(groups))
				for i, g := range groups {
					rows[i] = []string{g.Name, fmt.Sprint(len(g.Members)), fmt.Sprint(len(g.Readers)), fmt.Sprint(len(g.IdPGroups)), g.AccessPoint}
				}
				writeTabs(a, []string{"GROUP", "MEMBERS", "READERS", "IDP GROUPS", "ACCESS POINT"}, rows)
				return nil
			}
			saved, err := a.loadSavedGroups()
			if err != nil {
				return err
			}
			out := make([]SavedGroupJSON, len(saved.Groups))
			for i, sg := range saved.Groups {
				out[i] = SavedGroupJSON{savedGroup: sg, Default: sg.Name == saved.Default}
				if _, err := a.readSavedGroup(ctx, c, sg); err != nil {
					out[i].Error = err.Error()
				} else {
					out[i].Readable = true
				}
			}
			if a.JSON {
				return a.writeJSON(FleetGroupsJSON{Saved: out})
			}
			if len(out) == 0 {
				a.printf("No report bucket in account %s and no saved groups.\n"+
					"A group's admin saves their group with: bedrock-admin fleet group use <access point ARN>\n"+
					"(the central admin gives it; bedrock-admin fleet group show <group> prints it).\n", c.Account)
				return nil
			}
			rows := make([][]string, len(out))
			for i, s := range out {
				def := ""
				if s.Default {
					def = "*"
				}
				rows[i] = []string{s.Name, def, yesNo(s.Readable), s.AccessPoint}
			}
			writeTabs(a, []string{"GROUP", "DEFAULT", "READABLE", "ACCESS POINT"}, rows)
			for _, s := range out {
				if s.Error != "" {
					a.printf("\n%s: %s\n", s.Name, s.Error)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&bucket, "bucket", "", "name of the central report bucket (default: the one fleet init tagged)")
	cmd.Flags().StringVar(&region, "region", "", "region of the bucket (default: the bucket's own)")
	return cmd
}

func (a *App) fleetGroupShowCmd() *cobra.Command {
	var bucket, region string
	cmd := &cobra.Command{
		Use:   "show <group>",
		Short: "Show a fleet group: members, readers, IdP groups and access point",
		Long: `fleet group show prints a group of the report bucket (central admin), or a group saved with
fleet group use (a group's admin), and for the central admin the command its readers run.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			name := args[0]
			if err := fleet.CheckGroupName(name); err != nil {
				return err
			}
			c, err := a.fleetClients(ctx, region)
			if err != nil {
				return err
			}
			rb, owner, err := a.bucketOwner(ctx, c, bucket, region)
			if err != nil {
				return err
			}
			var g fleet.Group
			if owner {
				got, err := readGroupIfAny(ctx, c.S3In(rb.Region), rb.Name, name)
				if err != nil {
					return err
				}
				if got == nil {
					return fmt.Errorf("no group %s in s3://%s", name, rb.Name)
				}
				g = *got
			} else {
				saved, err := a.loadSavedGroups()
				if err != nil {
					return err
				}
				sg, ok := saved.find(name)
				if !ok {
					return fmt.Errorf("group %s isn't saved: run bedrock-admin fleet group use <access point ARN> first", name)
				}
				if g, err = a.readSavedGroup(ctx, c, sg); err != nil {
					return err
				}
			}
			if a.JSON {
				return a.writeJSON(g)
			}
			none := func(s []string) string {
				if len(s) == 0 {
					return "-"
				}
				return strings.Join(s, "\n  ")
			}
			a.printf("Group %s\nAccess point: %s\nMembers:\n  %s\nReaders:\n  %s\nIdP groups:\n  %s\n",
				g.Name, g.AccessPoint, none(g.Members), none(g.Readers), none(g.IdPGroups))
			if !g.UpdatedAt.IsZero() {
				a.printf("Updated: %s\n", g.UpdatedAt.UTC().Format("2006-01-02 15:04 UTC"))
			}
			if owner {
				a.printGroupUse(g)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&bucket, "bucket", "", "name of the central report bucket (default: the one fleet init tagged)")
	cmd.Flags().StringVar(&region, "region", "", "region of the bucket (default: the bucket's own)")
	return cmd
}

func (a *App) fleetGroupUseCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "use <access point ARN | group>",
		Short: "For a group's admin: save a fleet group, so fleet report shows it",
		Long: `fleet group use checks that the profile may read the group through its access point (the ARN
the central admin gives you; fleet group add and show print it) and saves it in
~/.config/bedrock-admin/fleet-groups.json as the default: plain fleet report then shows the group.
With the name of a group already saved, it makes that one the default. fleet report --group
<group> shows another saved group.`,
		Example: `  bedrock-admin fleet group use arn:aws:s3:eu-west-1:111122223333:accesspoint/bedrock-team-a
  bedrock-admin fleet group use team-b`,
		Args: cobra.ExactArgs(1),
		ValidArgsFunction: func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
			return a.savedGroupNames(), cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			saved, err := a.loadSavedGroups()
			if err != nil {
				return err
			}
			sg, ok := saved.find(args[0])
			if !ok {
				name, _, _, err := fleet.GroupFromAccessPoint(args[0])
				if err != nil {
					if fleet.CheckGroupName(args[0]) == nil {
						return fmt.Errorf("group %s isn't saved: pass its access point ARN (arn:aws:s3:<region>:<account>:accesspoint/bedrock-%s)", args[0], args[0])
					}
					return err
				}
				sg = savedGroup{Name: name, AccessPoint: args[0]}
			}
			c, err := a.fleetClients(ctx, "")
			if err != nil {
				return err
			}
			g, err := a.readSavedGroup(ctx, c, sg)
			if err != nil {
				return err
			}
			saved.put(sg)
			if err := a.saveSavedGroups(saved); err != nil {
				return err
			}
			a.printf("Saved group %s (%d members) as the default: bedrock-admin fleet report shows it.\n", g.Name, len(g.Members))
			return nil
		},
	}
	return cmd
}

// readSavedGroup reads a saved group through its access point.
func (a *App) readSavedGroup(ctx context.Context, c *awsx.Clients, sg savedGroup) (fleet.Group, error) {
	_, region, _, err := fleet.GroupFromAccessPoint(sg.AccessPoint)
	if err != nil {
		return fleet.Group{}, err
	}
	g, err := fleet.ReadGroup(ctx, c.S3In(region), sg.AccessPoint, sg.Name)
	switch {
	case awsx.IsAccessDenied(err) || awsx.IsNotFound(err):
		return g, fmt.Errorf("%s can't read group %s through %s: ask the central admin to add it as a reader "+
			"(bedrock-admin fleet group add %s --reader <its role ARN>), and allow s3:GetObject on %s/object/* "+
			"and s3:ListBucket on the access point in its IAM policy", c.CallerArn, sg.Name, sg.AccessPoint, sg.Name, sg.AccessPoint)
	case err != nil:
		return g, fmt.Errorf("reading group %s through %s: %w", sg.Name, sg.AccessPoint, err)
	}
	return g, nil
}

// savedGroup is a group saved with fleet group use.
type savedGroup struct {
	Name        string `json:"name"`
	AccessPoint string `json:"access_point"`
}

// savedGroups is the file of the groups saved with fleet group use.
type savedGroups struct {
	Default string       `json:"default,omitempty"`
	Groups  []savedGroup `json:"groups"`
}

func (s savedGroups) find(name string) (savedGroup, bool) {
	for _, g := range s.Groups {
		if g.Name == name || g.AccessPoint == name {
			return g, true
		}
	}
	return savedGroup{}, false
}

// put saves g, replacing a group with its name, and makes it the default.
func (s *savedGroups) put(g savedGroup) {
	s.Groups = slices.DeleteFunc(s.Groups, func(o savedGroup) bool { return o.Name == g.Name })
	s.Groups = append(s.Groups, g)
	sort.Slice(s.Groups, func(i, j int) bool { return s.Groups[i].Name < s.Groups[j].Name })
	s.Default = g.Name
}

func (a *App) groupsPath() (string, error) {
	if a.GroupsFile != "" {
		return a.GroupsFile, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("finding the home directory for the saved groups: %w", err)
	}
	return filepath.Join(home, ".config", "bedrock-admin", "fleet-groups.json"), nil
}

func (a *App) loadSavedGroups() (savedGroups, error) {
	var s savedGroups
	p, err := a.groupsPath()
	if err != nil {
		return s, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("%s: %w", p, err)
	}
	return s, nil
}

func (a *App) saveSavedGroups(s savedGroups) error {
	p, err := a.groupsPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (a *App) savedGroupNames() []string {
	s, err := a.loadSavedGroups()
	if err != nil {
		return nil
	}
	var names []string
	for _, g := range s.Groups {
		names = append(names, g.Name)
	}
	return names
}

func (a *App) writeJSON(v any) error {
	enc := json.NewEncoder(a.Out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func (a *App) warnAll(problems []string) {
	for _, p := range problems {
		_, _ = fmt.Fprintf(a.Err, "warning: %s\n", p)
	}
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
