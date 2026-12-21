// Package account checks and makes the one-time account setup (Steps 1.1–1.9).
package account

import (
	"context"
	"fmt"
	"io"
	"maps"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// Env is what every step needs.
type Env struct {
	C   *awsx.Clients
	Cfg *config.Config
	// Out receives progress during apply.
	Out io.Writer
	// Dir is where apply writes bedrock-block-policy.json.
	Dir string
	// Version is bedrock-admin's version, sent in the central report.
	Version string
	// Now is the clock for timestamps such as applied_by; nil means time.Now.
	Now func() time.Time

	// bucketRegion caches the region of the shared cost export bucket a reader reads ("" until
	// looked up, or when this setup owns its bucket).
	bucketRegion string
	// retentionTurning are the regions this plan sets to data retention none, where Step 1.5 then
	// makes a test call to each model.
	retentionTurning map[string]bool
}

func (e *Env) logf(format string, a ...any) {
	if e.Out != nil {
		_, _ = fmt.Fprintf(e.Out, format+"\n", a...)
	}
}

func (e *Env) item(step, target string) *plan.Item {
	return &plan.Item{Section: "account", Step: step, Target: target, Op: plan.OK, Status: "ok"}
}

// owned reports whether an existing resource, named after this config's id, carries the id's
// bedrock-admin:id tag. Otherwise it marks the item as a conflict.
func (e *Env) owned(it *plan.Item, id string) bool {
	switch id {
	case e.Cfg.ID:
		return true
	case "":
		it.Status = "exists without a " + policy.IDTag + " tag (made outside bedrock-admin); remove it, then apply"
	default:
		it.Status = "tagged " + policy.IDTag + "=" + id + ", not " + e.Cfg.ID + "; remove it, then apply"
	}
	it.Op = plan.Conflict
	return false
}

func (e *Env) tags() map[string]string { return map[string]string{policy.IDTag: e.Cfg.ID} }

// keptTags are the tags of the resources an org cleanup job must leave alone: cost_export.tags and
// bedrock-admin:id.
func (e *Env) keptTags() map[string]string {
	t := maps.Clone(e.Cfg.CostExport.Tags)
	if t == nil {
		t = map[string]string{}
	}
	maps.Copy(t, e.tags())
	return t
}

// Plan observes every step and returns its items, each with an Apply func when it's a change.
func (e *Env) Plan(ctx context.Context) ([]*plan.Item, error) {
	var out []*plan.Item
	steps := []func(context.Context) ([]*plan.Item, error){
		e.costExport, e.denyPolicy, e.pauseTopic, e.monthlyLambda, e.dataRetention, e.models, e.baselineNotes, e.costTag,
		e.webSearch, e.iamUsersPolicy, e.product,
	}
	for _, s := range steps {
		items, err := s(ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	return out, nil
}

func one(it *plan.Item) []*plan.Item { return []*plan.Item{it} }
