package account

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// NoGlobalBaselineVersion is the first release without the global. Claude models in the baseline.
// A setup last applied by an older one, with models: listed, loses them on its next apply.
const NoGlobalBaselineVersion = "v2.1.0"

// GlobalBaselineWarning tells the admin what users with global. Claude models must do.
func GlobalBaselineWarning(by string) string {
	return fmt.Sprintf("the global. Claude models are no longer baseline models (this setup was last applied with %s): "+
		"after this apply personal roles may call only models: and the us. and eu. baseline models. "+
		"Users with global.anthropic.claude-* IDs in their Claude Code settings run bedrock claude and copy the new settings; "+
		"users whose bedrock profile region is outside the US and EU first run bedrock setup --region us-east-1 --yes "+
		"(or an EU region). To keep the global. models, list them under models:", by)
}

// baselineNotes tells the admin about the baseline: none in a region outside the US and EU, and the
// global. Claude models a setup upgraded from an older bedrock-admin loses.
func (e *Env) baselineNotes(ctx context.Context) ([]*plan.Item, error) {
	var out []*plan.Item
	if !config.Supported(e.Cfg.Region) {
		it := e.item("1.5", "baseline models")
		it.Op, it.Status = plan.Info, "none in "+e.Cfg.Region+": only models under models: will work"
		out = append(out, it)
	}
	if len(e.Cfg.Models) == 0 || slices.ContainsFunc(e.Cfg.Models, func(m string) bool {
		return strings.HasPrefix(m, "global.") && policy.IsClaude(m)
	}) {
		return out, nil // any Claude model stays allowed, or the file keeps global. Claude ones
	}
	f, err := e.C.Lambda.GetFunctionConfiguration(ctx, &lambda.GetFunctionConfigurationInput{FunctionName: aws.String(policy.LambdaName(e.Cfg.ID))})
	if awsx.IsNotFound(err) || awsx.IsAccessDenied(err) {
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading Lambda %s: %w", policy.LambdaName(e.Cfg.ID), err)
	}
	var env map[string]string
	if f.Environment != nil {
		env = f.Environment.Variables
	}
	if w := globalBaselineNote(env); w != "" {
		it := e.item("1.5", "global. Claude models")
		it.Op, it.Status, it.Warnings = plan.Info, "no longer baseline models", []string{w}
		out = append(out, it)
	}
	return out, nil
}

// globalBaselineNote is GlobalBaselineWarning when the setup's Lambda was last applied by a
// bedrock-admin older than NoGlobalBaselineVersion, or one that doesn't record its version.
func globalBaselineNote(env map[string]string) string {
	v := appliedVersion(env)
	switch {
	case v == "":
		return GlobalBaselineWarning("an older bedrock-admin")
	case olderThan(v, NoGlobalBaselineVersion):
		return GlobalBaselineWarning("bedrock-admin " + v)
	}
	return ""
}
