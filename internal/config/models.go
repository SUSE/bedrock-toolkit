package config

import (
	"slices"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"

	bedrocktoolkit "github.com/SUSE/bedrock-toolkit"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// Geo returns the region's inference profile prefix: us. or eu., else global. (apac. doesn't offer
// the current Claude models).
func Geo(region string) string {
	geo := strings.SplitN(region, "-", 2)[0]
	if geo != "us" && geo != "eu" {
		geo = "global"
	}
	return geo + "."
}

// Supported reports whether a region is in the US or the EU: the baseline models have only us. and
// eu. inference profiles, so other regions have none.
func Supported(region string) bool { return Geo(region) != "global." }

// WithGeo adds the region's prefix to model IDs that have none.
func WithGeo(region string, models []string) []string {
	out := []string{}
	for _, m := range models {
		if policy.FoundationModelID(m) == m {
			m = Geo(region) + m
		}
		out = append(out, m)
	}
	return out
}

// ClaudeModels returns the Opus, Sonnet and Haiku models bedrock claude uses in a region: the first
// of each family among the region's baseline models (BaselineModels), or "" when models.toml has none.
func ClaudeModels(region string) (opus, sonnet, haiku string) {
	pick := func(family string) string {
		for _, m := range BaselineModels(region) {
			if strings.Contains(m, "anthropic.claude-"+family) {
				return m
			}
		}
		return ""
	}
	return pick("opus"), pick("sonnet"), pick("haiku")
}

// CallableModels returns the models of a list that can be called from a region: other geographies'
// us. and eu. inference profiles don't exist there.
func CallableModels(region string, models []string) []string {
	out := []string{}
	for _, m := range models {
		if ModelRegion(region, m) == region {
			out = append(out, m)
		}
	}
	return out
}

// EnableModels returns the models Step 1.5 enables and doctor test-calls: models: followed by the
// baseline Claude models with every prefix, and the other providers' baseline models (US only) when
// the setup's region is in their geography; also when models: is empty. Each is called from
// ModelRegion, as users in other regions call them too.
func (c *Config) EnableModels() []string {
	var base []string
	for _, m := range BaselineAllGeos() {
		if policy.IsClaude(m) || strings.HasPrefix(m, Geo(c.Region)) {
			base = append(base, m)
		}
	}
	return appendMissing(c.Models, base)
}

// geoRegions are where Step 1.5 enables another geography's inference profiles.
var geoRegions = map[string]string{"us.": "us-east-1", "eu.": "eu-central-1"}

// ModelRegion returns the region to call a model from: the setup's region, unless the model is a
// us. or eu. inference profile of another geography, which only that geography's regions offer.
func ModelRegion(region, model string) string {
	for geo, r := range geoRegions {
		if strings.HasPrefix(model, geo) && Geo(region) != geo {
			return r
		}
	}
	return region
}

// AllowedModels returns the models personal roles may call: nil when models: is empty (any Claude
// model except Fable), else models: followed by the baseline models it doesn't list, with every
// geography's prefix (BaselineAllGeos): each user's CLI picks the prefix from the user's own region,
// which can differ from the setup's.
func (c *Config) AllowedModels() []string {
	if len(c.Models) == 0 {
		return nil
	}
	return appendMissing(c.Models, BaselineAllGeos())
}

func appendMissing(list, more []string) []string {
	out := slices.Clone(list)
	for _, m := range more {
		if !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	return out
}

var baseline = sync.OnceValues(func() ([]string, error) { return ParseModelsTOML(bedrocktoolkit.ModelsTOML) })

// BaselineModels returns the built-in models.toml entries for a region: those with the region's
// prefix (Geo: us. or eu.); none outside the US and EU (see Supported).
func BaselineModels(region string) []string {
	out := []string{}
	for _, m := range BaselineAllGeos() {
		if strings.HasPrefix(m, Geo(region)) {
			out = append(out, m)
		}
	}
	return out
}

// RegionModels returns the models a personal role allows that a user in a region should use: the
// allowed ones the region can call that aren't baseline models, then the region's baseline models.
// With nil (any Claude model allowed), only the region's baseline models.
func RegionModels(region string, allowed []string) []string {
	var own []string
	for _, m := range CallableModels(region, allowed) {
		if !slices.Contains(BaselineAllGeos(), m) {
			own = append(own, m)
		}
	}
	return appendMissing(own, BaselineModels(region))
}

// BaselineAllGeos returns every model in the built-in models.toml, whatever its prefix: personal
// roles may call them all, as each user's CLI picks the prefix from the user's own region. An ID
// without a prefix gets us. and eu.
func BaselineAllGeos() []string {
	m, err := baseline()
	if err != nil {
		panic("built-in models.toml: " + err.Error()) // TestBaselineModels guards it
	}
	out := []string{}
	for _, id := range m {
		ids := []string{id}
		if policy.FoundationModelID(id) == id {
			ids = []string{"us." + id, "eu." + id}
		}
		for _, id := range ids {
			if !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	return out
}

// ParseModelsTOML reads a models.toml, keeping only models personal roles may call.
func ParseModelsTOML(b []byte) ([]string, error) {
	var f struct {
		Models []string `toml:"models"`
	}
	if _, err := toml.Decode(string(b), &f); err != nil {
		return nil, err
	}
	var out []string
	for _, m := range f.Models {
		if m = strings.TrimSpace(m); m != "" && policy.AllowedModel(m) {
			out = append(out, m)
		}
	}
	return out, nil
}
