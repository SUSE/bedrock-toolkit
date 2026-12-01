package fleetcli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

// fleetSource is what fleet report reads: the bucket (or a group's access point) and the part of it.
type fleetSource struct {
	S3 *s3.Client
	// Bucket is the bucket's name, or the group's access point ARN.
	Bucket string
	Scope  fleet.Scope
	// Group keeps only its members' reports, when reading a group.
	Group *fleet.Group
}

// fleetSource finds what fleet report reads, by tier:
//   - the central admin (the profile owns the bucket, or may list all of it): every setup, or
//     with --group what the group's readers see;
//   - a group's admin (no bucket of their own): the group saved with fleet group use (--group
//     picks another saved one), through its access point.
//
// A setup's admin reads none of it: bedrock-admin usage shows their setup from its own cost export.
func (a *App) fleetSource(ctx context.Context, c *awsx.Clients, bucket, region, group string) (*fleetSource, error) {
	if group != "" {
		if err := fleet.CheckGroupName(group); err != nil {
			return nil, err
		}
	}
	if bucket == "" {
		rb, owner, err := a.bucketOwner(ctx, c, "", region)
		if err != nil {
			return nil, err
		}
		if !owner {
			return a.savedGroupSource(ctx, c, group)
		}
		a.Info("Using report bucket %s in %s.\n", rb.Name, rb.Region)
		return groupScope(ctx, &fleetSource{S3: c.S3In(rb.Region), Bucket: rb.Name, Scope: fleet.All}, group)
	}
	got, exists, err := c.BucketRegion(ctx, bucket)
	switch {
	case awsx.IsAccessDenied(err):
		// Outside the bucket's organization nobody may read its region; --region says it.
		if got = region; got == "" {
			return nil, fmt.Errorf("may not read the region of bucket %s: pass --region", bucket)
		}
	case err != nil:
		return nil, fmt.Errorf("reading bucket %s: %w", bucket, err)
	case !exists:
		return nil, fmt.Errorf("bucket %s doesn't exist", bucket)
	case region != "" && got != region:
		return nil, fmt.Errorf("bucket %s is in %s; pass --region %s", bucket, got, got)
	}
	src := &fleetSource{S3: c.S3In(got), Bucket: bucket, Scope: fleet.All}
	_, err = src.S3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), MaxKeys: aws.Int32(1)})
	switch {
	case err == nil:
		return groupScope(ctx, src, group)
	case !awsx.IsAccessDenied(err):
		return nil, fmt.Errorf("listing s3://%s: %w", bucket, err)
	case group != "":
		return nil, fmt.Errorf("may not read the groups of bucket %s: a group's admin runs bedrock-fleet group use <access point ARN>, then fleet report --group %s without --bucket", bucket, group)
	}
	return nil, fmt.Errorf("may not read s3://%s: only the central admin reads the whole bucket.\n"+
		"  Setup admin: bedrock-admin usage shows your setup's users and spend.\n"+
		"  Fleet view of several setups: ask the central admin for a group, then run bedrock-fleet group use <access point ARN>", bucket)
}

// groupScope narrows a full read of the bucket to group's members, as its readers see them.
func groupScope(ctx context.Context, src *fleetSource, group string) (*fleetSource, error) {
	if group == "" {
		return src, nil
	}
	g, err := readGroupIfAny(ctx, src.S3, src.Bucket, group)
	if err != nil {
		return nil, err
	}
	if g == nil {
		return nil, fmt.Errorf("no group %s in s3://%s (bedrock-fleet group list shows them)", group, src.Bucket)
	}
	src.Scope, src.Group = g.Scope(), g
	return src, nil
}

// savedGroupSource reads group, or the default saved group, through its access point.
func (a *App) savedGroupSource(ctx context.Context, c *awsx.Clients, group string) (*fleetSource, error) {
	saved, err := a.loadSavedGroups()
	if err != nil {
		return nil, err
	}
	if group == "" {
		group = saved.Default
	}
	if group == "" {
		return nil, fmt.Errorf("no report bucket in account %s, and no saved group.\n"+
			"  Central admin: create the bucket with bedrock-fleet init.\n"+
			"  Group admin: save your group with bedrock-fleet group use <access point ARN>.\n"+
			"  Setup admin: bedrock-admin usage shows your setup's users and spend", c.Account)
	}
	sg, ok := saved.find(group)
	if !ok {
		return nil, fmt.Errorf("group %s isn't saved: run bedrock-fleet group use <access point ARN> (the central admin gives it)", group)
	}
	g, err := a.readSavedGroup(ctx, c, sg)
	if err != nil {
		return nil, err
	}
	_, region, _, _ := fleet.GroupFromAccessPoint(sg.AccessPoint)
	a.Info("Showing group %s.\n", g.Name)
	return &fleetSource{S3: c.S3In(region), Bucket: sg.AccessPoint, Scope: g.Scope(), Group: &g}, nil
}

// completeGroups completes --group: the saved groups, and the bucket's for the central admin.
func (a *App) completeGroups(cmd *cobra.Command, _ []string, _ string) ([]string, cobra.ShellCompDirective) {
	names := a.savedGroupNames()
	ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
	defer cancel()
	if c, err := a.ProfileClients(ctx, ""); err == nil {
		if found, err := findReportBuckets(ctx, c); err == nil && len(found) == 1 {
			if more, err := fleet.ListGroupNames(ctx, c.S3In(found[0].Region), found[0].Name); err == nil {
				names = append(names, more...)
			}
		}
	}
	sort.Strings(names)
	return slices.Compact(names), cobra.ShellCompDirectiveNoFileComp
}

// FleetGroupRowJSON is one group of fleet report --by group --json.
type FleetGroupRowJSON = fleet.GroupSummary

// FleetByGroupJSON is fleet report --by group --json.
type FleetByGroupJSON struct {
	Groups   []FleetGroupRowJSON `json:"groups"`
	Problems []string            `json:"problems,omitempty"`
}

// fleetReportByGroup prints one line per group: every group of the bucket for the central admin,
// the saved groups for a group's admin.
func (a *App) fleetReportByGroup(ctx context.Context, c *awsx.Clients, bucket, region string, accounts, ids []string, compare string, now time.Time) error {
	month := now.UTC().Format("2006-01")
	out := FleetByGroupJSON{Groups: []FleetGroupRowJSON{}}
	add := func(g fleet.Group, reports []fleet.Report, us, own, prev map[string]*usage.FleetUsage) error {
		reports, err := fleet.Filter(reports, accounts, ids)
		if err != nil {
			return err
		}
		reports = slices.Clone(reports)
		fleet.UseTrackedSpend(reports, own)
		row := fleet.SummarizeGroup(g, reports, us, month)
		if compare != "" {
			fleet.CompareGroup(&row, g, reports, us, prev, month, compare, now)
		}
		out.Groups = append(out.Groups, row)
		return nil
	}
	readPrev := func(s3c *s3.Client, bucket string, reports []fleet.Report) (map[string]*usage.FleetUsage, error) {
		if compare == "" {
			return nil, nil
		}
		return fleet.ReadUsage(ctx, s3c, bucket, compare, reports)
	}
	rb, owner, err := a.bucketOwner(ctx, c, bucket, region)
	switch {
	case err != nil:
		return err
	case owner:
		s3c := c.S3In(rb.Region)
		groups, problems, err := fleet.ReadGroups(ctx, s3c, rb.Name)
		if err != nil {
			return err
		}
		reports, more, err := fleet.Read(ctx, s3c, rb.Name)
		if err != nil {
			return err
		}
		out.Problems = slices.Concat(problems, more)
		us, err := fleet.ReadUsage(ctx, s3c, rb.Name, month, reports)
		if err != nil {
			return err
		}
		own, err := fleet.OwnUsage(ctx, s3c, rb.Name, month, reports, us)
		if err != nil {
			return err
		}
		prev, err := readPrev(s3c, rb.Name, reports)
		if err != nil {
			return err
		}
		for _, g := range groups {
			if err := add(g, reports, us, own, prev); err != nil {
				return err
			}
		}
	case bucket != "":
		return errors.New("--by group: you may not read the bucket's groups")
	default:
		saved, err := a.loadSavedGroups()
		if err != nil {
			return err
		}
		if len(saved.Groups) == 0 {
			return errors.New("--by group: no report bucket in this account and no saved groups (bedrock-fleet group use <access point ARN>)")
		}
		for _, sg := range saved.Groups {
			g, err := a.readSavedGroup(ctx, c, sg)
			if err != nil {
				out.Problems = append(out.Problems, err.Error())
				continue
			}
			_, gregion, _, _ := fleet.GroupFromAccessPoint(sg.AccessPoint)
			s3c := c.S3In(gregion)
			reports, problems, err := fleet.ReadScope(ctx, s3c, sg.AccessPoint, g.Scope())
			if err != nil {
				return err
			}
			for _, p := range problems {
				out.Problems = append(out.Problems, g.Name+": "+p)
			}
			us, err := fleet.ReadUsage(ctx, s3c, sg.AccessPoint, month, g.Keep(reports))
			if err != nil {
				return err
			}
			own, err := fleet.OwnUsage(ctx, s3c, sg.AccessPoint, month, g.Keep(reports), us)
			if err != nil {
				return err
			}
			prev, err := readPrev(s3c, sg.AccessPoint, g.Keep(reports))
			if err != nil {
				return err
			}
			if err := add(g, reports, us, own, prev); err != nil {
				return err
			}
		}
	}
	if a.JSON {
		return a.writeJSON(out)
	}
	defer a.warnAll(out.Problems)
	return writeFleetByGroup(a, out.Groups, now)
}

// writeFleetByGroup prints one line per group, by spend.
func writeFleetByGroup(a *App, groups []FleetGroupRowJSON, now time.Time) error {
	if len(groups) == 0 {
		if a.fleetFormat != "csv" {
			a.Printf("No groups yet.\n")
		}
		return nil
	}
	groups = slices.Clone(groups)
	fleet.SortGroupSummaries(groups)
	header := []string{"GROUP", "MEMBERS", "SETUPS", "ONBOARDED", "ACTIVE", "SPEND (USD)"}
	compare := ""
	for _, g := range groups {
		compare = cmpOr(compare, g.Compare)
	}
	if compare != "" {
		header = append(header, "TRACKED (USD)", "VS "+strings.ToUpper(shortMonth(compare)))
	}
	var rows, shareRows [][]string
	for _, g := range groups {
		active, shareActive := "-", ""
		if g.Active != nil {
			active, shareActive = fmt.Sprintf("%d/%d", *g.Active, g.Onboarded), fmt.Sprint(*g.Active)
		}
		row := []string{g.Group, fmt.Sprint(len(g.Members)), fmt.Sprint(g.Setups), fmt.Sprint(g.Onboarded), active, usd(g.SpendUSD)}
		share := slices.Clone(row)
		share[4] = shareActive
		if compare != "" {
			row = append(row, usdOr(g.TrackedUSD, "-"), changeText(g.ChangePercent))
			share = append(share, usdOr(g.TrackedUSD, ""), changeText(g.ChangePercent))
		}
		rows, shareRows = append(rows, row), append(shareRows, share)
	}
	note := "SETUPS, ONBOARDED and SPEND count the installed setups this month; a setup in two groups counts in both."
	var more []string
	if compare != "" {
		more = append(more, fmt.Sprintf("TRACKED: this month's tracked spend of the group's setups, from their daily usage; VS %s: against the same days of %s.",
			strings.ToUpper(shortMonth(compare)), monthName(compare)))
	}
	if a.sharing() {
		return a.writeShare("Fleet report by group, "+now.UTC().Format("January 2, 2006"), []shareTable{{Header: header, Rows: shareRows}},
			append([]string{note, "ACTIVE: users who spent at least $0.01 this month; empty when no setup of the group sends daily usage yet."}, more...))
	}
	writeTabs(a, header, rows)
	a.Printf("\n%s\nACTIVE: users who spent at least $0.01 this month, of those onboarded; - when no setup sends daily usage yet.\n",
		strings.TrimSpace(note))
	for _, m := range more {
		a.Printf("%s\n", m)
	}
	return nil
}
