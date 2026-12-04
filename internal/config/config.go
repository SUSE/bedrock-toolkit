// Package config loads and validates bedrock.yaml, the single source of truth for an account's
// Bedrock setup and its users.
package config

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// Defaults applied when the file leaves a value out.
// DefaultLimitUSD is the limit configure and export suggest for a new bedrock.yaml.
const DefaultLimitUSD = 100.0

const (
	DefaultPauseAtPercent = 100
	DefaultNotify         = "owner"
	DefaultPrefix         = "cur"
	DefaultSnapshotPrefix = "bedrock-admin/snapshots"
	// DefaultAdminPermissionSet is the permission set bedrock-admin block exempts from its deny.
	DefaultAdminPermissionSet = "BedrockAdmin"
	EnvConfig                 = "BEDROCK_ADMIN_CONFIG"
	// MaxBucketTags is how many cost_export.tags fit: S3 allows 50 tags, bedrock-admin:id is one.
	MaxBucketTags = 49
)

// DefaultAlertAtPercent is used when neither the user nor defaults set alert_at_percent.
var DefaultAlertAtPercent = []int{80}

type Config struct {
	ID string `yaml:"id" json:"id"`
	// DisplayID is the original spelling of id from bedrock.yaml when it contains '-' or '_'
	// separators. ID is always the canonical form (separators stripped) after ApplyDefaults.
	DisplayID  string     `yaml:"-" json:"display_id,omitempty"`
	Account    string     `yaml:"account" json:"account"`
	Region     string     `yaml:"region" json:"region"`
	Profile    string     `yaml:"profile,omitempty" json:"profile,omitempty"`
	Product    string     `yaml:"product" json:"product"`
	Models     []string   `yaml:"models,omitempty" json:"models,omitempty"`
	Defaults   Defaults   `yaml:"defaults" json:"defaults"`
	CostExport CostExport `yaml:"cost_export" json:"cost_export"`
	// LegacyBlock is the removed block_direct_calls: section, kept only to warn about it.
	LegacyBlock *yaml.Node `yaml:"block_direct_calls,omitempty" json:"-"`
	WebSearch   WebSearch  `yaml:"web_search,omitempty" json:"web_search,omitempty"`
	// DataRetention is the Bedrock data retention mode kept in the account's regions.
	DataRetention DataRetention `yaml:"data_retention,omitempty" json:"data_retention,omitempty"`
	Report        Report        `yaml:"report,omitempty" json:"report,omitempty"`
	SSO           SSO           `yaml:"sso,omitempty" json:"sso,omitempty"`
	Users         []User        `yaml:"users" json:"users"`

	// Path is the file the config was read from ("" when built in memory).
	Path string `yaml:"-" json:"-"`
}

type Defaults struct {
	LimitUSD               *float64 `yaml:"limit_usd,omitempty" json:"limit_usd,omitempty"`
	PauseAtPercent         *int     `yaml:"pause_at_percent,omitempty" json:"pause_at_percent,omitempty"`
	AlertAtPercent         *[]int   `yaml:"alert_at_percent,omitempty,flow" json:"alert_at_percent,omitempty"`
	Notify                 string   `yaml:"notify,omitempty" json:"notify,omitempty"`
	AdditionalNotifyEmails []string `yaml:"additional_notify_emails,omitempty,flow" json:"additional_notify_emails,omitempty"`
}

type CostExport struct {
	Bucket string `yaml:"bucket" json:"bucket"`
	Prefix string `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	// Name of the Data Exports export; default bedrock-cur-<id>.
	Name string `yaml:"name,omitempty" json:"name,omitempty"`
	// SnapshotPrefix is where the monthly Lambda writes snapshots; default bedrock-admin/snapshots, or
	// bedrock-admin/snapshots-<id> with shared_with.
	SnapshotPrefix string `yaml:"snapshot_prefix,omitempty" json:"snapshot_prefix,omitempty"`
	// SharedWith is the id of another setup in the account whose cost export this setup reads
	// instead of creating its own (AWS allows 5 exports per account); for new setups only.
	SharedWith string `yaml:"shared_with,omitempty" json:"shared_with,omitempty"`
	// Tags are extra tags on the bucket, the daily-run Lambda and its two roles, such as ones an org
	// cleanup job requires; apply adds or corrects them and never removes tags.
	Tags map[string]string `yaml:"tags,omitempty" json:"tags,omitempty"`
}

// WebSearch turns on the AgentCore Web Search gateway for every user.
// Data retention modes in the file.
const (
	RetentionNone      = "none"
	RetentionUnmanaged = "unmanaged"
)

// DataRetention sets the Bedrock data retention mode of the account, which AWS keeps per region and
// applies to every model called there. Mode none (the default) means nothing is written to durable
// storage, and models that need retention (Claude Fable) are refused in those regions.
type DataRetention struct {
	// Mode is "none" (the default when empty) or "unmanaged" (leave every region alone). An explicit
	// "none" also replaces a mode someone set on purpose; left empty, such a region is a conflict.
	Mode string `yaml:"mode,omitempty" json:"mode,omitempty"`
	// Regions limits mode none to these regions; empty: every region the account has enabled.
	Regions []string `yaml:"regions,omitempty" json:"regions,omitempty"`
}

// Managed reports whether apply keeps the mode at none.
func (d DataRetention) Managed() bool { return d.Mode != RetentionUnmanaged }

// Override reports whether the file asks for none even where someone set another mode.
func (d DataRetention) Override() bool { return d.Mode == RetentionNone }

// Summary describes the setting for the central report: "none in every region", "none in
// us-east-1, us-west-2" or "unmanaged".
func (d DataRetention) Summary() string {
	switch {
	case !d.Managed():
		return RetentionUnmanaged
	case len(d.Regions) == 0:
		return "none in every region"
	}
	return "none in " + strings.Join(d.Regions, ", ")
}

type WebSearch struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// ExcludeDomains are left out of every search result.
	ExcludeDomains []string `yaml:"exclude_domains,omitempty" json:"exclude_domains,omitempty"`
}

// Report turns on central reporting: a summary of this setup is written to a bucket that a central
// admin owns (see bedrock-fleet). Off when Bucket is empty.
type Report struct {
	Bucket string `yaml:"bucket,omitempty" json:"bucket,omitempty"`
	// Region of the bucket.
	Region string `yaml:"region,omitempty" json:"region,omitempty"`
	// IncludeEmails adds each user's email, kind, set-up and pause state; false sends counts only.
	// Unset means true: read it with Emails.
	IncludeEmails *bool `yaml:"include_emails,omitempty" json:"include_emails,omitempty"`
}

// Emails reports whether the report sends each user's email: true unless include_emails is false.
func (r Report) Emails() bool { return r.IncludeEmails == nil || *r.IncludeEmails }

// SSO is the IAM Identity Center sign-in of the users, for the bedrock setup commands apply
// prints: with it, bedrock setup creates the user's SSO profile and signs in. Off when StartURL is
// empty.
type SSO struct {
	StartURL string `yaml:"start_url,omitempty" json:"start_url,omitempty"`
	// Region is the region of IAM Identity Center.
	Region string `yaml:"region,omitempty" json:"region,omitempty"`
	// Role is the users' permission set; empty lets each user pick one of theirs.
	Role string `yaml:"role,omitempty" json:"role,omitempty"`
}

// Enabled reports whether central reporting is on.
func (r Report) Enabled() bool { return r.Bucket != "" }

// WebSearchRegions are the regions where AgentCore Web Search is available.
var WebSearchRegions = []string{"us-east-1", "eu-west-1", "ap-northeast-1"}

type User struct {
	Email                  string   `yaml:"email" json:"email"`
	Name                   string   `yaml:"name,omitempty" json:"name,omitempty"`
	LimitUSD               *float64 `yaml:"limit_usd,omitempty" json:"limit_usd,omitempty"`
	PauseAtPercent         *int     `yaml:"pause_at_percent,omitempty" json:"pause_at_percent,omitempty"`
	AlertAtPercent         *[]int   `yaml:"alert_at_percent,omitempty,flow" json:"alert_at_percent,omitempty"`
	Notify                 string   `yaml:"notify,omitempty" json:"notify,omitempty"`
	AdditionalNotifyEmails []string `yaml:"additional_notify_emails,omitempty,flow" json:"additional_notify_emails,omitempty"`
	// Product overrides the file's product tag on this user's role.
	Product string `yaml:"product,omitempty" json:"product,omitempty"`
	// IAMUser is an existing IAM user that may also assume the personal role.
	IAMUser string `yaml:"iam_user,omitempty" json:"iam_user,omitempty"`
}

// Resolved is a user with every default applied and every derived name filled in.
type Resolved struct {
	Email                  string   `json:"email"`
	Name                   string   `json:"name"`
	CustomName             bool     `json:"-"`
	RoleName               string   `json:"role"`
	BudgetName             string   `json:"budget"`
	LimitUSD               float64  `json:"limit_usd"`
	PauseAtPercent         int      `json:"pause_at_percent"`
	AlertAtPercent         []int    `json:"alert_at_percent"`
	Notify                 string   `json:"notify"`
	AdditionalNotifyEmails []string `json:"additional_notify_emails,omitempty"`
	Product                string   `json:"product"`
	IAMUser                string   `json:"iam_user,omitempty"`
}

// NotifyEmails returns the primary recipient followed by any additional recipients.
func (r Resolved) NotifyEmails() []string {
	return append([]string{r.Notify}, r.AdditionalNotifyEmails...)
}

// TriggerUSD is the spend at which the user is paused.
func (r Resolved) TriggerUSD() float64 {
	return math.Round(r.LimitUSD*float64(r.PauseAtPercent)) / 100
}

var (
	idRe      = regexp.MustCompile(`^[a-z0-9]{1,20}$`)
	rawIDRe   = regexp.MustCompile(`^[a-z0-9]+(?:[-_][a-z0-9]+)*$`)
	exportRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)
	accountRe = regexp.MustCompile(`^[0-9]{12}$`)
	regionRe  = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]$`)
	emailRe   = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)
	nameRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,29}$`)
	bucketRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	productRe = regexp.MustCompile(`^[A-Za-z0-9 _.:/=+@-]{1,128}$`)
	iamUserRe = regexp.MustCompile(`^[A-Za-z0-9+=,.@_-]{1,64}$`)
	domainRe  = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)
	tagKeyRe  = regexp.MustCompile(`^[\p{L}\p{N} _.:/=+@-]{1,128}$`)
	tagValRe  = regexp.MustCompile(`^[\p{L}\p{N} _.:/=+@-]{0,256}$`)
	invalidCh = regexp.MustCompile(`[^a-z0-9.-]+`)
)

// IsEmail reports whether s looks like an email address.
func IsEmail(s string) bool { return emailRe.MatchString(s) }

// NameFromEmail derives a user's short name from the local part of their email.
func NameFromEmail(email string) string {
	local := strings.ToLower(strings.SplitN(email, "@", 2)[0])
	n := strings.Trim(invalidCh.ReplaceAllString(local, "-"), "-.")
	if len(n) > MaxNameLen {
		n = strings.Trim(n[:MaxNameLen], "-.")
	}
	return n
}

var idStripper = strings.NewReplacer("-", "", "_", "")

// CanonicalID returns id with '-' and '_' separators removed. Every AWS resource name, IAM path,
// S3 key and report key uses the canonical form.
func CanonicalID(id string) string { return idStripper.Replace(id) }

// ValidCanonicalID reports whether id is a canonical setup id: 1-20 lowercase letters and digits.
func ValidCanonicalID(id string) bool { return idRe.MatchString(id) }

// ValidID reports whether id is a valid setup id: lowercase letters and digits with optional single
// '-' or '_' separators, starting and ending with a letter or digit, whose canonical form is 1-20
// characters.
func ValidID(id string) bool { return rawIDRe.MatchString(id) && idRe.MatchString(CanonicalID(id)) }

// Display returns the original spelling of the setup's id (with any '-' or '_' separators) when
// present, else its canonical ID.
func (c *Config) Display() string {
	if c.DisplayID != "" {
		return c.DisplayID
	}
	return c.ID
}

// MaxNameLen is the longest user name: bedrock-user-<id>-<name> must fit IAM's 64 characters.
const MaxNameLen = 30

// ValidationError lists every problem found in a file.
type ValidationError struct{ Problems []string }

func (e *ValidationError) Error() string {
	return "invalid config:\n  - " + strings.Join(e.Problems, "\n  - ")
}

// Find returns the config file to use: flag, then $BEDROCK_ADMIN_CONFIG, then ./bedrock.yaml, then
// ~/.config/bedrock-admin/bedrock.yaml.
func Find(flag string) (string, error) {
	if flag != "" {
		return flag, nil
	}
	if env := os.Getenv(EnvConfig); env != "" {
		return env, nil
	}
	if _, err := os.Stat("bedrock.yaml"); err == nil {
		return "bedrock.yaml", nil
	}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".config", "bedrock-admin", "bedrock.yaml")
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", errors.New("no config file: pass -f, set $BEDROCK_ADMIN_CONFIG, or create ./bedrock.yaml (bedrock-admin configure)")
}

// Load reads, expands !include and validates a config file.
func Load(path string) (*Config, error) {
	c, err := Parse(path)
	if err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// Parse reads a config file without validating it.
func Parse(path string) (*Config, error) {
	node, err := readNode(path, map[string]bool{})
	if err != nil {
		return nil, err
	}
	var c Config
	if err := node.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.Path = path
	c.ApplyDefaults()
	return &c, nil
}

func readNode(path string, seen map[string]bool) (*yaml.Node, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if seen[abs] {
		return nil, fmt.Errorf("%s: !include loop", path)
	}
	seen[abs] = true
	defer delete(seen, abs)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if doc.Kind == 0 {
		return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}, nil
	}
	if err := expandIncludes(&doc, filepath.Dir(path), seen); err != nil {
		return nil, err
	}
	if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 {
		return doc.Content[0], nil
	}
	return &doc, nil
}

func expandIncludes(n *yaml.Node, dir string, seen map[string]bool) error {
	for i, c := range n.Content {
		if c.Tag == "!include" {
			if c.Kind != yaml.ScalarNode {
				return fmt.Errorf("line %d: !include needs a file name", c.Line)
			}
			p := c.Value
			if !filepath.IsAbs(p) {
				p = filepath.Join(dir, p)
			}
			inc, err := readNode(p, seen)
			if err != nil {
				return err
			}
			n.Content[i] = inc
			continue
		}
		if err := expandIncludes(c, dir, seen); err != nil {
			return err
		}
	}
	return nil
}

// ExportOwner is the canonical id whose cost export this setup reads: cost_export.shared_with, else its own id.
func (c *Config) ExportOwner() string {
	if c.CostExport.SharedWith != "" {
		return CanonicalID(c.CostExport.SharedWith)
	}
	return CanonicalID(c.ID)
}

// ApplyDefaults fills in values the file may leave out.
func (c *Config) ApplyDefaults() {
	if ValidID(c.ID) {
		if canon := CanonicalID(c.ID); canon != c.ID {
			c.DisplayID = c.ID
			c.ID = canon
		}
	}
	if ValidID(c.CostExport.SharedWith) {
		c.CostExport.SharedWith = CanonicalID(c.CostExport.SharedWith)
	}
	if c.CostExport.Prefix == "" {
		c.CostExport.Prefix = DefaultPrefix
	}
	owner := c.ExportOwner()
	if c.CostExport.Name == "" {
		if owner != "" {
			c.CostExport.Name = policy.ExportName(owner)
		}
	}
	if c.CostExport.SnapshotPrefix == "" {
		c.CostExport.SnapshotPrefix = DefaultSnapshotPrefix
		if c.CostExport.SharedWith != "" {
			c.CostExport.SnapshotPrefix += "-" + c.ID
		}
	}
	c.CostExport.Prefix = strings.Trim(c.CostExport.Prefix, "/")
	c.CostExport.SnapshotPrefix = strings.Trim(c.CostExport.SnapshotPrefix, "/")
	if c.CostExport.Bucket == "" && c.Account != "" && owner != "" {
		c.CostExport.Bucket = policy.BucketName(c.Account, owner)
	}
	if c.Defaults.Notify == "" {
		c.Defaults.Notify = DefaultNotify
	}
}

// Validate checks the whole file and reports every problem at once.
func (c *Config) Validate() error {
	var p []string
	add := func(format string, a ...any) { p = append(p, fmt.Sprintf(format, a...)) }

	rawID := c.Display()
	if !ValidID(rawID) {
		add("id: must be 1-20 lowercase letters and digits, with optional single '-' or '_' separators, starting and ending with a letter or digit (got %q)", rawID)
	}
	if !accountRe.MatchString(c.Account) {
		add("account: must be a 12-digit AWS account ID, in quotes (got %q)", c.Account)
	}
	if !regionRe.MatchString(c.Region) {
		add("region: not an AWS region (got %q)", c.Region)
	}
	if !productRe.MatchString(c.Product) {
		add("product: required; letters, digits, spaces and _.:/=+@- only (got %q)", c.Product)
	}
	if c.SSO != (SSO{}) {
		if !strings.HasPrefix(c.SSO.StartURL, "https://") || strings.ContainsAny(c.SSO.StartURL, " \t") {
			add("sso.start_url: must be the https:// SSO start URL, such as https://example.awsapps.com/start (got %q)", c.SSO.StartURL)
		}
		if !regionRe.MatchString(c.SSO.Region) {
			add("sso.region: must be the region of IAM Identity Center (got %q)", c.SSO.Region)
		}
		if strings.ContainsAny(c.SSO.Role, " \t") {
			add("sso.role: not a permission set name (%q)", c.SSO.Role)
		}
	}
	seenModel := map[string]bool{}
	for i, m := range c.Models {
		if strings.TrimSpace(m) == "" || strings.ContainsAny(m, " \t") {
			add("models[%d]: not a model ID (%q)", i, m)
		}
		if !policy.AllowedModel(m) {
			add("models[%d]: %s can't be called from personal roles (they may call %s)", i, m, policy.AllowedModelsText())
		}
		if seenModel[m] {
			add("models[%d]: %s is listed twice", i, m)
		}
		seenModel[m] = true
	}
	if c.Defaults.LimitUSD != nil {
		if msg := checkLimit(*c.Defaults.LimitUSD); msg != "" {
			add("defaults.limit_usd: %s", msg)
		}
	}
	if c.Defaults.PauseAtPercent != nil && !percentOK(*c.Defaults.PauseAtPercent) {
		add("defaults.pause_at_percent: must be 1-200 (got %d)", *c.Defaults.PauseAtPercent)
	}
	if c.Defaults.AlertAtPercent != nil {
		for _, msg := range checkAlerts(*c.Defaults.AlertAtPercent) {
			add("defaults.alert_at_percent: %s", msg)
		}
	}
	if msg := checkNotify(c.Defaults.Notify); msg != "" {
		add("defaults.notify: %s", msg)
	}
	checkAdditionalEmails := func(where string, emails []string) {
		for i, email := range emails {
			if !IsEmail(email) {
				add("%s[%d]: not a budget email address (got %q)", where, i, email)
			}
		}
	}
	checkAdditionalEmails("defaults.additional_notify_emails", c.Defaults.AdditionalNotifyEmails)
	const maxBudgetEmails = 10
	// Count the default primary too, so a defaults list that is too long is reported once, not for every user.
	defaultPrimary := c.Defaults.Notify
	if defaultPrimary == "owner" {
		defaultPrimary = ""
	}
	defaultsTooMany := false
	if n := 1 + len(mergeNotifyEmails(defaultPrimary, c.Defaults.AdditionalNotifyEmails)); n > maxBudgetEmails {
		add("defaults.additional_notify_emails: AWS Budgets allows at most %d distinct email recipients including notify (got %d)", maxBudgetEmails, n)
		defaultsTooMany = true
	}
	if !bucketRe.MatchString(c.CostExport.Bucket) {
		add("cost_export.bucket: not a valid S3 bucket name (got %q)", c.CostExport.Bucket)
	}
	if strings.Contains(c.CostExport.Prefix, "//") {
		add("cost_export.prefix: must not contain '//'")
	}
	if !exportRe.MatchString(c.CostExport.Name) {
		add("cost_export.name: lowercase letters, digits and '-' only (got %q)", c.CostExport.Name)
	}
	if sw := c.CostExport.SharedWith; sw != "" {
		switch {
		case !ValidID(sw):
			add("cost_export.shared_with: an id is 1-20 lowercase letters and digits, with optional single '-' or '_' separators (got %q)", sw)
		case CanonicalID(sw) == CanonicalID(rawID):
			add("cost_export.shared_with: the id of another setup, not this one (%s)", sw)
		}
		if len(c.CostExport.Tags) > 0 {
			add("cost_export.tags: not with shared_with; the bucket belongs to id %s", sw)
		}
	}
	if len(c.CostExport.Tags) > MaxBucketTags {
		add("cost_export.tags: at most %d tags (S3 allows 50; bedrock-admin uses one)", MaxBucketTags)
	}
	for _, k := range slices.Sorted(maps.Keys(c.CostExport.Tags)) {
		switch {
		case !tagKeyRe.MatchString(k):
			add("cost_export.tags: key %q must be 1-128 letters, digits, spaces and _.:/=+@-", k)
		case strings.HasPrefix(strings.ToLower(k), "aws:"):
			add("cost_export.tags: key %q: the aws: prefix is reserved by AWS", k)
		case k == policy.IDTag:
			add("cost_export.tags: key %q is set by bedrock-admin", k)
		}
		if v := c.CostExport.Tags[k]; !tagValRe.MatchString(v) {
			add("cost_export.tags.%s: value must be at most 256 letters, digits, spaces and _.:/=+@- (got %q)", k, v)
		}
	}
	if c.WebSearch.Enabled && !slices.Contains(WebSearchRegions, c.Region) {
		add("web_search.enabled: web search is only available in %s (region is %q)", strings.Join(WebSearchRegions, ", "), c.Region)
	}
	if len(c.WebSearch.ExcludeDomains) > 100 {
		add("web_search.exclude_domains: at most 100 domains (got %d)", len(c.WebSearch.ExcludeDomains))
	}
	if c.Report.Enabled() {
		if !bucketRe.MatchString(c.Report.Bucket) {
			add("report.bucket: not a valid S3 bucket name (got %q)", c.Report.Bucket)
		}
		if !regionRe.MatchString(c.Report.Region) {
			add("report.region: the region of report.bucket is required (got %q)", c.Report.Region)
		}
	} else if c.Report.Region != "" || (c.Report.IncludeEmails != nil && *c.Report.IncludeEmails) {
		add("report: bucket is required when region or include_emails is set")
	}
	switch c.DataRetention.Mode {
	case "", RetentionNone:
	case RetentionUnmanaged:
		if len(c.DataRetention.Regions) > 0 {
			add("data_retention.regions: not with mode unmanaged, which leaves every region alone")
		}
	default:
		add("data_retention.mode: none or unmanaged (got %q)", c.DataRetention.Mode)
	}
	seenRegion := map[string]bool{}
	for i, r := range c.DataRetention.Regions {
		if !regionRe.MatchString(r) {
			add("data_retention.regions[%d]: not an AWS region (got %q)", i, r)
		}
		if seenRegion[r] {
			add("data_retention.regions[%d]: %s is listed twice", i, r)
		}
		seenRegion[r] = true
	}
	seenDomain := map[string]bool{}
	for i, d := range c.WebSearch.ExcludeDomains {
		if !domainRe.MatchString(d) {
			add("web_search.exclude_domains[%d]: not a lowercase domain name like example.com (got %q)", i, d)
		}
		if seenDomain[d] {
			add("web_search.exclude_domains[%d]: %s is listed twice", i, d)
		}
		seenDomain[d] = true
	}

	emails := map[string]int{}
	names := map[string]int{}
	iamUsers := map[string]int{}
	for i, u := range c.Users {
		where := fmt.Sprintf("users[%d]", i)
		if u.Email != "" {
			where = fmt.Sprintf("users[%d] (%s)", i, u.Email)
		}
		if !emailRe.MatchString(u.Email) {
			add("%s: email: not an email address (got %q)", where, u.Email)
		} else {
			key := strings.ToLower(u.Email)
			if j, ok := emails[key]; ok {
				add("%s: email: duplicate of users[%d]", where, j)
			}
			emails[key] = i
		}
		name := u.Name
		if name == "" {
			name = NameFromEmail(u.Email)
		}
		if !nameRe.MatchString(name) {
			add("%s: name: must be 1-30 lowercase letters, digits, '.' or '-' (got %q); set name:", where, name)
		} else {
			if j, ok := names[name]; ok {
				add("%s: name: %q is also used by users[%d]; set a different name:", where, name, j)
			}
			names[name] = i
		}
		if u.LimitUSD != nil {
			if msg := checkLimit(*u.LimitUSD); msg != "" {
				add("%s: limit_usd: %s", where, msg)
			}
		} else if c.Defaults.LimitUSD == nil {
			add("%s: limit_usd: not set, and defaults.limit_usd is not set either", where)
		}
		if u.PauseAtPercent != nil && !percentOK(*u.PauseAtPercent) {
			add("%s: pause_at_percent: must be 1-200 (got %d)", where, *u.PauseAtPercent)
		}
		if u.AlertAtPercent != nil {
			for _, msg := range checkAlerts(*u.AlertAtPercent) {
				add("%s: alert_at_percent: %s", where, msg)
			}
		}
		if u.Notify != "" {
			if msg := checkNotify(u.Notify); msg != "" {
				add("%s: notify: %s", where, msg)
			}
		}
		checkAdditionalEmails(where+": additional_notify_emails", u.AdditionalNotifyEmails)
		if n := 1 + len(mergeNotifyEmails(c.notifyAddress(u), c.Defaults.AdditionalNotifyEmails, u.AdditionalNotifyEmails)); n > maxBudgetEmails && !defaultsTooMany {
			add("%s: additional_notify_emails: AWS Budgets allows at most %d distinct email recipients including notify (got %d)", where, maxBudgetEmails, n)
		}
		if u.Product != "" && !productRe.MatchString(u.Product) {
			add("%s: product: letters, digits, spaces and _.:/=+@- only (got %q)", where, u.Product)
		}
		if u.IAMUser != "" {
			if !iamUserRe.MatchString(u.IAMUser) {
				add("%s: iam_user: not an IAM user name (got %q)", where, u.IAMUser)
			}
			// IAM user names are case-insensitive.
			key := strings.ToLower(u.IAMUser)
			if j, ok := iamUsers[key]; ok {
				add("%s: iam_user: %s is also used by users[%d]", where, u.IAMUser, j)
			}
			iamUsers[key] = i
		}
	}
	if len(p) > 0 {
		return &ValidationError{Problems: p}
	}
	return nil
}

func checkLimit(v float64) string {
	if v <= 0 || v > 1_000_000 || math.IsNaN(v) {
		return fmt.Sprintf("must be more than 0 and at most 1000000 (got %s)", strconv.FormatFloat(v, 'f', -1, 64))
	}
	if math.Abs(v*100-math.Round(v*100)) > 1e-6 {
		return fmt.Sprintf("at most two decimals (got %v)", v)
	}
	return ""
}

func percentOK(v int) bool { return v >= 1 && v <= 200 }

func checkAlerts(a []int) []string {
	var p []string
	seen := map[int]bool{}
	for _, v := range a {
		if !percentOK(v) {
			p = append(p, fmt.Sprintf("each value must be 1-200 (got %d)", v))
		}
		if seen[v] {
			p = append(p, fmt.Sprintf("%d is listed twice", v))
		}
		seen[v] = true
	}
	if len(a) > 4 {
		p = append(p, "at most 4 alerts (AWS Budgets allows 5 notifications per budget; the pause uses one)")
	}
	return p
}

func checkNotify(v string) string {
	if v == "owner" || emailRe.MatchString(v) {
		return ""
	}
	return fmt.Sprintf("must be \"owner\" or an email address (got %q)", v)
}

// Resolve applies defaults to every user. Call Validate first.
func (c *Config) Resolve() []Resolved {
	out := make([]Resolved, 0, len(c.Users))
	for _, u := range c.Users {
		out = append(out, c.ResolveUser(u))
	}
	return out
}

func (c *Config) ResolveUser(u User) Resolved {
	r := Resolved{Email: u.Email, Name: u.Name, CustomName: u.Name != ""}
	if r.Name == "" {
		r.Name = NameFromEmail(u.Email)
	}
	id := CanonicalID(c.ID)
	r.RoleName, r.BudgetName = policy.UserRoleName(id, r.Name), policy.BudgetName(id, r.Name)
	switch {
	case u.LimitUSD != nil:
		r.LimitUSD = *u.LimitUSD
	case c.Defaults.LimitUSD != nil:
		r.LimitUSD = *c.Defaults.LimitUSD
	}
	r.PauseAtPercent = DefaultPauseAtPercent
	if u.PauseAtPercent != nil {
		r.PauseAtPercent = *u.PauseAtPercent
	} else if c.Defaults.PauseAtPercent != nil {
		r.PauseAtPercent = *c.Defaults.PauseAtPercent
	}
	alerts := DefaultAlertAtPercent
	if u.AlertAtPercent != nil {
		alerts = *u.AlertAtPercent
	} else if c.Defaults.AlertAtPercent != nil {
		alerts = *c.Defaults.AlertAtPercent
	}
	r.AlertAtPercent = append([]int{}, alerts...)
	sort.Ints(r.AlertAtPercent)
	r.Notify = c.notifyAddress(u)
	r.AdditionalNotifyEmails = mergeNotifyEmails(r.Notify, c.Defaults.AdditionalNotifyEmails, u.AdditionalNotifyEmails)
	r.Product, r.IAMUser = u.Product, u.IAMUser
	if r.Product == "" {
		r.Product = c.Product
	}
	return r
}

func (c *Config) notifyAddress(u User) string {
	notify := u.Notify
	if notify == "" {
		notify = c.Defaults.Notify
	}
	if notify == "" || notify == "owner" {
		return u.Email
	}
	return notify
}

func mergeNotifyEmails(primary string, lists ...[]string) []string {
	seen := map[string]bool{strings.ToLower(primary): true}
	var emails []string
	for _, list := range lists {
		for _, email := range list {
			key := strings.ToLower(email)
			if !seen[key] {
				emails = append(emails, email)
				seen[key] = true
			}
		}
	}
	return emails
}

// FindUser returns the resolved user with this email (case-insensitive) or name.
func (c *Config) FindUser(who string) (Resolved, bool) {
	for _, r := range c.Resolve() {
		if strings.EqualFold(r.Email, who) || r.Name == who {
			return r, true
		}
	}
	return Resolved{}, false
}

// ExportPrefix is the S3 key prefix the export writes to: <prefix>/<name>.
func (c *Config) ExportPrefix() string {
	if c.CostExport.Prefix == "" {
		return c.CostExport.Name
	}
	return c.CostExport.Prefix + "/" + c.CostExport.Name
}

// Marshal renders a config as YAML, the way export and configure write it.
func Marshal(c *Config) ([]byte, error) {
	out := *c
	if out.DisplayID != "" {
		out.ID = out.DisplayID
	}
	var b strings.Builder
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(&out); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}
