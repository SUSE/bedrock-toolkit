package account

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/account"
	atypes "github.com/aws/aws-sdk-go-v2/service/account/types"
	"github.com/aws/aws-sdk-go-v2/service/bedrock"
	btypes "github.com/aws/aws-sdk-go-v2/service/bedrock/types"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/par"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
)

// retentionConcurrency bounds the per-region reads and writes of the data retention mode.
const retentionConcurrency = 8

// regionMode is the data retention mode read in one region.
type regionMode struct {
	region string
	mode   string // "" when unread
	// noBedrock: the region has no Bedrock endpoint. denied: the mode can't be read (no rights, or an
	// SCP). err: any other failure.
	noBedrock, denied bool
	err               error
}

type retentionAPI interface {
	GetAccountDataRetention(context.Context, *bedrock.GetAccountDataRetentionInput, ...func(*bedrock.Options)) (*bedrock.GetAccountDataRetentionOutput, error)
	PutAccountDataRetention(context.Context, *bedrock.PutAccountDataRetentionInput, ...func(*bedrock.Options)) (*bedrock.PutAccountDataRetentionOutput, error)
}

// readMode reads the account's data retention mode in one region.
func readMode(ctx context.Context, c retentionAPI, region string) regionMode {
	out, err := c.GetAccountDataRetention(ctx, &bedrock.GetAccountDataRetentionInput{})
	switch {
	case err == nil:
		return regionMode{region: region, mode: string(out.Mode)}
	case awsx.IsDNSNotFound(err):
		return regionMode{region: region, noBedrock: true}
	case awsx.IsAccessDenied(err):
		return regionMode{region: region, denied: true}
	}
	return regionMode{region: region, err: err}
}

// enabledRegions lists the regions the account has enabled.
func enabledRegions(ctx context.Context, c *account.Client) ([]string, error) {
	var out []string
	p := account.NewListRegionsPaginator(c, &account.ListRegionsInput{
		RegionOptStatusContains: []atypes.RegionOptStatus{atypes.RegionOptStatusEnabled, atypes.RegionOptStatusEnabledByDefault}})
	for p.HasMorePages() {
		r, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, x := range r.Regions {
			if x.RegionName != nil {
				out = append(out, *x.RegionName)
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// retentionPlan is what the data retention item does with the regions read.
type retentionPlan struct {
	set       []string // to set to none
	conflicts []string // another mode someone chose, kept ("region (mode)")
	unread    []string // regions whose mode can't be read
	none      int      // regions already at none
}

// planRetention sorts the regions: inherit (never set) is set to none; another mode someone chose is
// a conflict, for the admin to change by hand; a region without Bedrock is skipped, unless the file
// listed it.
func planRetention(modes []regionMode, listed bool) retentionPlan {
	var p retentionPlan
	for _, m := range modes {
		switch {
		case m.noBedrock:
			if listed {
				p.unread = append(p.unread, m.region+" (no Bedrock there)")
			}
		case m.denied:
			p.unread = append(p.unread, m.region+" (access denied)")
		case m.err != nil:
			p.unread = append(p.unread, fmt.Sprintf("%s (%s)", m.region, awsx.ErrorReason(m.err)))
		case m.mode == string(btypes.DataRetentionModeNone):
			p.none++
		case m.mode == "" || m.mode == string(btypes.DataRetentionModeInherit):
			p.set = append(p.set, m.region)
		default:
			p.conflicts = append(p.conflicts, fmt.Sprintf("%s (%s)", m.region, m.mode))
		}
	}
	return p
}

// fill turns the plan into the item: a conflict, an update that sets none, or ok.
func (p retentionPlan) fill(it *plan.Item, put func(ctx context.Context, regions []string) error) {
	for _, u := range p.unread {
		it.Warnings = append(it.Warnings, "can't read or set the data retention mode in "+u)
	}
	switch {
	case len(p.conflicts) > 0:
		it.Op = plan.Conflict
		it.Status = "set to another mode on purpose in " + strings.Join(p.conflicts, ", ") +
			"; bedrock-admin never replaces a mode someone chose: to use none there, set it yourself " +
			"(aws bedrock put-account-data-retention --mode none --region <region>, or the Bedrock console), " +
			"or list only the other regions under data_retention.regions"
	case len(p.set) > 0:
		it.Op = plan.Update
		it.Details = []string{fmt.Sprintf("set none in %s", strings.Join(p.set, ", "))}
		regions := slices.Clone(p.set)
		it.Apply = func(ctx context.Context) error { return put(ctx, regions) }
	case p.none > 0:
		it.Status = fmt.Sprintf("none in %d regions", p.none)
	default:
		it.Op, it.Status = plan.Info, "no region to check"
	}
}

// UnmanagedRetentionWarning is the warning of data_retention.mode: unmanaged on every plan and doctor.
const UnmanagedRetentionWarning = "data retention isn't managed (data_retention.mode: unmanaged), which is not recommended: " +
	"remove it so apply keeps the mode at none, where AWS keeps no prompts or completions"

// dataRetention keeps the Bedrock data retention mode at none in the account's regions (or the
// file's data_retention.regions), before Step 1.5's first calls. It records the regions it turns to
// none, where models then get a test call.
func (e *Env) dataRetention(ctx context.Context) ([]*plan.Item, error) {
	d := e.Cfg.DataRetention
	it := e.item("1.5", "data retention")
	if !d.Managed() {
		it.Op, it.Status = plan.Info, "unmanaged"
		it.Warnings = []string{UnmanagedRetentionWarning}
		return []*plan.Item{it}, nil
	}
	regions := slices.Clone(d.Regions)
	if len(regions) == 0 {
		var err error
		if regions, err = enabledRegions(ctx, e.C.AccountAPI); err != nil {
			if !awsx.IsAccessDenied(err) {
				return nil, fmt.Errorf("listing the account's regions: %w", err)
			}
			it.Op, it.Status = plan.Info, "can't list the account's regions (account:ListRegions); list them under data_retention.regions"
			return []*plan.Item{it}, nil
		}
	}
	modes := make([]regionMode, len(regions))
	_ = par.Do(len(regions), retentionConcurrency, func(i int) error {
		modes[i] = readMode(ctx, e.C.BedrockIn(regions[i]), regions[i])
		return nil
	})
	p := planRetention(modes, len(d.Regions) > 0)
	p.fill(it, func(ctx context.Context, regions []string) error {
		errs := make([]error, len(regions))
		_ = par.Do(len(regions), retentionConcurrency, func(i int) error {
			_, err := e.C.BedrockIn(regions[i]).PutAccountDataRetention(ctx,
				&bedrock.PutAccountDataRetentionInput{Mode: btypes.DataRetentionModeNone})
			if err != nil {
				errs[i] = fmt.Errorf("setting data retention to none in %s: %w", regions[i], err)
			}
			return nil
		})
		return errors.Join(errs...)
	})
	if it.Op == plan.Update {
		e.retentionTurning = map[string]bool{}
		for _, r := range p.set {
			e.retentionTurning[r] = true
		}
	}
	return []*plan.Item{it}, nil
}
