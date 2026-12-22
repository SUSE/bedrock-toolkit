// Package fleet reads how far a setup's users got (onboarded, set up, paused) and builds and sends
// the optional central report.
package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/pause"
)

// Kinds of user.
const (
	KindSSO     = "sso"
	KindIAMUser = "iam-user"
)

// User is one onboarded user as the account sees it: a personal role with a pause action.
type User struct {
	Email          string      `json:"email"`
	Role           string      `json:"role"`
	Budget         string      `json:"budget"`
	Kind           string      `json:"kind"`
	Product        string      `json:"product,omitempty"`
	IAMUsers       []string    `json:"iam_users,omitempty"`
	LastUsed       time.Time   `json:"last_used,omitzero"`
	State          pause.State `json:"state"`
	LimitUSD       float64     `json:"limit_usd"`
	SpendUSD       float64     `json:"spend_usd"`
	PauseAtPercent int         `json:"pause_at_percent,omitempty"`
	AlertAtPercent []int       `json:"alert_at_percent,omitempty"`
	Notify         []string    `json:"notify,omitempty"`
	// Regions is where the user called models from this month (billing), the most spend first;
	// only the daily Lambda knows it.
	Regions []string `json:"regions,omitempty"`
}

// SetRegions sets each user's Regions from regions, keyed by lower-case email.
func SetRegions(us []User, regions map[string][]string) {
	for i := range us {
		us[i].Regions = regions[strings.ToLower(us[i].Email)]
	}
}

// NearLimitPercent is the share of the limit from which a user is near it.
const NearLimitPercent = 80

// NearLimit reports whether the user spent at least NearLimitPercent of their limit.
func (u User) NearLimit() bool {
	return u.LimitUSD > 0 && u.SpendUSD >= u.LimitUSD*NearLimitPercent/100
}

// SetUp reports whether the user's personal role has been used: bedrock setup uses it, so a used
// role means the user set up their machine.
func (u User) SetUp() bool { return !u.LastUsed.IsZero() }

// Paused reports whether the user can't call models now.
func (u User) Paused() bool { return u.State == pause.Paused || u.State == pause.PausedByHand }

// RoleGetter reads a role (for RoleLastUsed).
type RoleGetter interface {
	GetRole(context.Context, *iam.GetRoleInput, ...func(*iam.Options)) (*iam.GetRoleOutput, error)
}

const concurrency = 5

// Collect reads every onboarded user of the manager's id, sorted by email.
func Collect(ctx context.Context, m *pause.Manager, roles RoleGetter) ([]User, error) {
	snap, discovered, err := m.TakeSnapshot(ctx, "")
	if err != nil {
		return nil, err
	}
	byBudget := map[string]pause.DiscoveredUser{}
	for _, d := range discovered {
		byBudget[d.User.Budget] = d
	}
	out := make([]User, len(snap.Users))
	errs := make([]error, len(snap.Users))
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i, s := range snap.Users {
		d := byBudget[s.Budget]
		u := User{Email: s.Email, Role: s.Role, Budget: s.Budget, Kind: KindSSO, Product: s.Product, IAMUsers: d.IAMUsers,
			State: s.State, LimitUSD: s.LimitUSD, SpendUSD: d.SpendUSD,
			PauseAtPercent: s.PauseAtPercent, AlertAtPercent: d.AlertAtPercent, Notify: d.Notify}
		if len(u.IAMUsers) > 0 {
			u.Kind = KindIAMUser
		}
		out[i] = u
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r, err := roles.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(u.Role)})
			if err != nil {
				errs[i] = fmt.Errorf("reading role %s: %w", u.Role, err)
				return
			}
			if r.Role != nil && r.Role.RoleLastUsed != nil && r.Role.RoleLastUsed.LastUsedDate != nil {
				out[i].LastUsed = r.Role.RoleLastUsed.LastUsedDate.UTC()
			}
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Email < out[j].Email })
	return out, nil
}

// Counts summarizes users.
type Counts struct {
	Onboarded int `json:"onboarded"`
	SetUp     int `json:"set_up"`
	Paused    int `json:"paused"`
	IAMUsers  int `json:"iam_users"`
	// NearLimit is the users who spent at least NearLimitPercent of their limit; missing in reports
	// from versions before it was added.
	NearLimit int `json:"near_limit,omitempty"`
}

// Count sums users up.
func Count(us []User) Counts {
	c := Counts{Onboarded: len(us)}
	for _, u := range us {
		if u.SetUp() {
			c.SetUp++
		}
		if u.Paused() {
			c.Paused++
		}
		if u.Kind == KindIAMUser {
			c.IAMUsers++
		}
		if u.NearLimit() {
			c.NearLimit++
		}
	}
	return c
}

// Text is the one-line summary.
func (c Counts) Text() string {
	s := fmt.Sprintf("%d onboarded, %d set up, %d paused", c.Onboarded, c.SetUp, c.Paused)
	if c.IAMUsers > 0 {
		s += fmt.Sprintf(" (%d with an IAM user)", c.IAMUsers)
	}
	return s
}

// Report statuses and sources.
const (
	StatusActive      = "active"
	StatusUninstalled = "uninstalled"
	// StatusMoved is an uninstalled setup whose users moved to the setup MovedTo in the same account.
	StatusMoved     = "moved"
	SourceApply     = "apply"
	SourceLambda    = "lambda"
	SourceUninstall = "uninstall"
	SourceMove      = "move"
)

// SchemaVersion is the report format version.
const SchemaVersion = 1

// Defaults are the setup's defaults for new users.
type Defaults struct {
	LimitUSD               float64  `json:"limit_usd"`
	PauseAtPercent         int      `json:"pause_at_percent"`
	AlertAtPercent         []int    `json:"alert_at_percent"`
	Notify                 string   `json:"notify,omitempty"`
	AdditionalNotifyEmails []string `json:"additional_notify_emails,omitempty"`
}

// Setup is the part of a report that comes from bedrock.yaml. apply passes it to the Lambda.
type Setup struct {
	ID string `json:"id"`
	// DisplayID is the original spelling of id from bedrock.yaml when it contains '-' or '_'
	// separators; empty when ID is already the display spelling.
	DisplayID      string   `json:"display_id,omitempty"`
	Region         string   `json:"region"`
	Version        string   `json:"version"`
	Product        string   `json:"product,omitempty"`
	Defaults       Defaults `json:"defaults"`
	Models         []string `json:"models,omitempty"`
	BaselineModels []string `json:"baseline_models,omitempty"`
	WebSearch      bool     `json:"web_search"`
	Bucket         string   `json:"bucket"`
	BucketRegion   string   `json:"bucket_region"`
	// IncludeEmails is always written, so a setup from before it became the default (absent) can be
	// told from one that opted out (false).
	IncludeEmails bool `json:"include_emails"`
	// SharedWith is cost_export.shared_with when this setup reads another setup's cost export.
	SharedWith string `json:"shared_with,omitempty"`
	// DataRetention is the setup's data_retention setting at its last apply (config Summary).
	DataRetention string `json:"data_retention,omitempty"`
	// AdminRoles are the recent IAM role or user ARNs that ran bedrock-admin apply for this setup,
	// newest first. Carried in REPORT_SETUP so daily Lambda reports preserve them.
	AdminRoles []string `json:"admin_roles,omitempty"`
	// AppliedBy records the recent callers (STS session name or IAM user name, ARN, time, version)
	// that ran bedrock-admin apply/move/uninstall, newest first, when include_emails is on.
	// Informational only; carried in REPORT_SETUP so daily Lambda reports preserve it.
	AppliedBy []Applier `json:"applied_by,omitempty"`
}

// Display returns DisplayID when set, else ID.
func (s Setup) Display() string {
	if s.DisplayID != "" {
		return s.DisplayID
	}
	return s.ID
}

// SetupFrom builds the setup part from the config.
func SetupFrom(cfg *config.Config, version string) Setup {
	d := cfg.ResolveUser(config.User{})
	displayID := ""
	if disp := cfg.Display(); disp != cfg.ID {
		displayID = disp
	}
	defNotify := ""
	if cfg.Defaults.Notify != "" && cfg.Defaults.Notify != config.DefaultNotify {
		defNotify = cfg.Defaults.Notify
	}
	var defAdditional []string
	if cfg.Report.Emails() && len(cfg.Defaults.AdditionalNotifyEmails) > 0 {
		defAdditional = append([]string(nil), cfg.Defaults.AdditionalNotifyEmails...)
	}
	if !cfg.Report.Emails() {
		defNotify = ""
	}
	return Setup{ID: cfg.ID, DisplayID: displayID, Region: cfg.Region, Version: version, Product: cfg.Product,
		Defaults: Defaults{LimitUSD: d.LimitUSD, PauseAtPercent: d.PauseAtPercent, AlertAtPercent: d.AlertAtPercent,
			Notify: defNotify, AdditionalNotifyEmails: defAdditional},
		Models: cfg.Models, BaselineModels: config.BaselineAllGeos(), WebSearch: cfg.WebSearch.Enabled,
		Bucket: cfg.Report.Bucket, BucketRegion: cfg.Report.Region,
		IncludeEmails: cfg.Report.Emails(), SharedWith: cfg.CostExport.SharedWith, DataRetention: cfg.DataRetention.Summary()}
}

// Person is one user in a report of a setup with include_emails on (the default).
type Person struct {
	Email string `json:"email"`
	// Role is the personal role's name (bedrock-user-<id>-<name>), so a user signed in with AWS
	// finds their own row; missing in reports from versions before it was added.
	Role    string `json:"role,omitempty"`
	Kind    string `json:"kind"`
	Product string `json:"product,omitempty"`
	SetUp   bool   `json:"set_up"`
	Paused  bool   `json:"paused"`
	// SpendUSD and LimitUSD are this month's budget spend and limit; Regions as in User. Missing in
	// reports from versions before they were added.
	SpendUSD float64  `json:"spend_usd,omitempty"`
	LimitUSD float64  `json:"limit_usd,omitempty"`
	Regions  []string `json:"regions,omitempty"`
	// Per-user overrides, populated only when they differ from the setup's defaults.
	PauseAtPercent int      `json:"pause_at_percent,omitempty"`
	AlertAtPercent []int    `json:"alert_at_percent,omitempty"`
	Notify         []string `json:"notify,omitempty"`
}

// Report is what a setup sends to the central bucket.
type Report struct {
	Schema  int    `json:"schema"`
	Account string `json:"account"`
	ID      string `json:"id"`
	// DisplayID is the original spelling of id from bedrock.yaml when it contains '-' or '_'
	// separators; absent in reports from older versions or canonical ids.
	DisplayID string `json:"display_id,omitempty"`
	Region    string `json:"region"`
	Version   string `json:"version"`
	// Product is the setup's default product; Products splits users and spend by each user's product.
	Product string `json:"product,omitempty"`
	Status  string `json:"status"`
	// MovedTo is the id the users moved to, with StatusMoved.
	MovedTo    string    `json:"moved_to,omitempty"`
	Source     string    `json:"source"`
	ReportedAt time.Time `json:"reported_at"`
	Defaults   Defaults  `json:"defaults"`
	// Models is models: of bedrock.yaml; empty means any allowed model (Claude, OpenAI, and policy.PartnerModels).
	Models []string `json:"models,omitempty"`
	// BaselineModels are the version's built-in baseline models (config.BaselineAllGeos) allowed
	// alongside Models; absent in reports from older versions.
	BaselineModels []string `json:"baseline_models,omitempty"`
	WebSearch      bool     `json:"web_search"`
	Users          Counts   `json:"users"`
	// Month and SpendUSD: the sum of the users' budgets' actual spend this month (lags up to a day).
	Month    string  `json:"month"`
	SpendUSD float64 `json:"spend_usd"`
	// SpendFrom is set by fleet report, not sent: "usage" when SpendUSD and the products' spend were
	// replaced by the tracked spend of the setup's daily usage (UseTrackedSpend).
	SpendFrom string           `json:"spend_from,omitempty"`
	Products  []ProductSummary `json:"products,omitempty"`
	// IncludeEmails is the setup's include_emails; nil in reports from versions that didn't send it.
	IncludeEmails *bool    `json:"include_emails,omitempty"`
	People        []Person `json:"people,omitempty"`
	// SharedWith is cost_export.shared_with when this setup reads another setup's cost export.
	SharedWith string `json:"shared_with,omitempty"`
	// ExportReaders lists other live setups in the account that read this setup's cost export;
	// populated by apply when available, omitted in older reports.
	ExportReaders []string `json:"export_readers,omitempty"`
	// DataRetention is the setup's data_retention setting at its last apply ("none in every
	// region", "none in <regions>" or "unmanaged"); omitted by versions before it.
	DataRetention string `json:"data_retention,omitempty"`
	// AdminRoles are the recent IAM role or user ARNs that ran bedrock-admin apply for this setup,
	// newest first. Absent in reports from older versions.
	AdminRoles []string `json:"admin_roles,omitempty"`
	// AppliedBy records the recent callers (STS session name or IAM user name, ARN, time, version)
	// that ran bedrock-admin apply/move/uninstall, newest first, when include_emails is on.
	// Informational only; visible only to global and group admins in the fleet web app.
	AppliedBy []Applier `json:"applied_by,omitempty"`
	// Config is a snapshot of the effective bedrock.yaml last applied for this setup.
	// Visible only to global admins in the fleet web app; stripped server-side for all other tiers.
	Config *ConfigSnapshot `json:"config,omitempty"`
}

// ProductSummary is one product's users and spend in a report.
type ProductSummary struct {
	Product  string  `json:"product"`
	Users    Counts  `json:"users"`
	SpendUSD float64 `json:"spend_usd"`
}

// ByProduct groups users by product (a user without one has the setup's), the most spend first.
func ByProduct(us []User, defaultProduct string) []ProductSummary {
	groups := map[string][]User{}
	for _, u := range us {
		p := u.Product
		if p == "" {
			p = defaultProduct
		}
		groups[p] = append(groups[p], u)
	}
	out := make([]ProductSummary, 0, len(groups))
	for p, g := range groups {
		s := ProductSummary{Product: p, Users: Count(g)}
		for _, u := range g {
			s.SpendUSD += u.SpendUSD
		}
		s.SpendUSD = cents(s.SpendUSD)
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SpendUSD != out[j].SpendUSD {
			return out[i].SpendUSD > out[j].SpendUSD
		}
		return out[i].Product < out[j].Product
	})
	return out
}

func cents(v float64) float64 { return float64(int64(v*100+0.5)) / 100 }

// Display returns DisplayID when set, else ID.
func (r Report) Display() string {
	if r.DisplayID != "" {
		return r.DisplayID
	}
	return r.ID
}

// Build makes a report.
func Build(s Setup, account, status, source string, us []User, now time.Time) Report {
	displayID := ""
	if s.DisplayID != "" && s.DisplayID != s.ID {
		displayID = s.DisplayID
	}
	var appliedBy []Applier
	if s.IncludeEmails && len(s.AppliedBy) > 0 {
		appliedBy = append([]Applier(nil), s.AppliedBy...)
	}
	r := Report{Schema: SchemaVersion, Account: account, ID: s.ID, DisplayID: displayID, Region: s.Region, Version: s.Version, Product: s.Product, Status: status,
		Source: source, ReportedAt: now.UTC().Truncate(time.Second), Defaults: s.Defaults, Models: s.Models,
		BaselineModels: append([]string(nil), s.BaselineModels...),
		WebSearch:      s.WebSearch, Users: Count(us), Month: now.UTC().Format("2006-01"), Products: ByProduct(us, s.Product),
		IncludeEmails: &s.IncludeEmails, SharedWith: s.SharedWith, DataRetention: s.DataRetention,
		AdminRoles: append([]string(nil), s.AdminRoles...), AppliedBy: appliedBy}
	defAlerts := sortedInts(s.Defaults.AlertAtPercent)
	for _, u := range us {
		r.SpendUSD += u.SpendUSD
		if s.IncludeEmails {
			p := u.Product
			if p == "" {
				p = s.Product
			}
			person := Person{Email: u.Email, Role: u.Role, Kind: u.Kind, Product: p, SetUp: u.SetUp(), Paused: u.Paused(),
				SpendUSD: cents(u.SpendUSD), LimitUSD: u.LimitUSD, Regions: u.Regions}
			if u.PauseAtPercent > 0 && u.PauseAtPercent != s.Defaults.PauseAtPercent {
				person.PauseAtPercent = u.PauseAtPercent
			}
			if ua := sortedInts(u.AlertAtPercent); len(ua) > 0 && !slices.Equal(ua, defAlerts) {
				person.AlertAtPercent = ua
			}
			if un := normEmails(u.Notify); len(un) > 0 && !slices.Equal(un, defaultNotifyFor(s.Defaults, u.Email)) {
				person.Notify = u.Notify
			}
			r.People = append(r.People, person)
		}
	}
	r.SpendUSD = cents(r.SpendUSD)
	return r
}

func sortedInts(in []int) []int {
	if len(in) == 0 {
		return nil
	}
	out := slices.Clone(in)
	sort.Ints(out)
	return slices.Compact(out)
}

func normEmails(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, e := range in {
		if s := strings.ToLower(strings.TrimSpace(e)); s != "" {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return slices.Compact(out)
}

func defaultNotifyFor(d Defaults, userEmail string) []string {
	primary := d.Notify
	if primary == "" || primary == config.DefaultNotify {
		primary = userEmail
	}
	all := make([]string, 0, 1+len(d.AdditionalNotifyEmails))
	if primary != "" {
		all = append(all, primary)
	}
	all = append(all, d.AdditionalNotifyEmails...)
	return normEmails(all)
}

// Key is the object key of a setup's report.
func Key(account, id string) string { return account + "/" + id + ".json" }

// UsageKey is a setup's daily usage of one month in the central bucket, written by the Lambda.
func UsageKey(account, id, month string) string {
	return account + "/" + id + "/usage/" + month + ".json"
}

// Putter writes an object.
type Putter interface {
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
}

// Send writes the report to the bucket.
func Send(ctx context.Context, p Putter, bucket string, r Report) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	_, err = p.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(Key(r.Account, r.ID)),
		Body: bytes.NewReader(b), ContentType: aws.String("application/json")})
	if err != nil {
		return fmt.Errorf("writing s3://%s/%s: %w", bucket, Key(r.Account, r.ID), err)
	}
	return nil
}

// Getter reads a single object from S3.
type Getter interface {
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// ReadOne reads a single setup report from the bucket. Returns (zero, false, nil) when the object
// does not exist or cannot be read (for example when the caller only has s3:PutObject).
func ReadOne(ctx context.Context, g Getter, bucket, account, id string) (Report, bool, error) {
	o, err := g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(Key(account, id))})
	if err != nil {
		if awsx.IsNotFound(err) || awsx.IsAccessDenied(err) {
			return Report{}, false, nil
		}
		return Report{}, false, err
	}
	defer func() { _ = o.Body.Close() }()
	var r Report
	if err := json.NewDecoder(o.Body).Decode(&r); err != nil {
		return Report{}, false, err
	}
	return r, true, nil
}

// Reader lists and reads the reports in the central bucket.
type Reader interface {
	ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// Scope is the part of the bucket to read: every report under Prefixes (listed; "" is the whole
// bucket) and the reports at Keys (read directly, for readers that may not list).
type Scope struct {
	Prefixes []string
	Keys     []string
}

// All is the whole bucket.
var All = Scope{Prefixes: []string{""}}

// Read returns the latest report of every setup in the bucket, sorted by account and id.
func Read(ctx context.Context, r Reader, bucket string) ([]Report, []string, error) {
	return ReadScope(ctx, r, bucket, All)
}

// ReadScope returns the latest report of every setup in scope, sorted by account and id, reading
// them in parallel (bounded). Listing the whole bucket must work; a prefix that can't be listed, a
// key that can't be read and an object that isn't a report are returned as problems, so one
// unreadable setup doesn't hide the others.
func ReadScope(ctx context.Context, r Reader, bucket string, sc Scope) ([]Report, []string, error) {
	var problems []string
	keys := slices.Clone(sc.Keys)
	direct := map[string]bool{}
	for _, k := range sc.Keys {
		direct[k] = true
	}
	for _, prefix := range sc.Prefixes {
		found, err := listReports(ctx, r, bucket, prefix)
		if err != nil {
			if prefix == "" {
				return nil, nil, err
			}
			problems = append(problems, fmt.Sprintf("%s: can't list: %v", prefix, err))
			continue
		}
		keys = append(keys, found...)
	}
	sort.Strings(keys)
	keys = slices.Compact(keys)
	reps := make([]*Report, len(keys))
	probs := make([]string, len(keys))
	forEach(len(keys), func(i int) {
		key := keys[i]
		g, err := r.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		switch {
		case err != nil && direct[key] && (awsx.IsNotFound(err) || awsx.IsAccessDenied(err)):
			// Without list rights S3 says access denied for a missing key too.
			probs[i] = fmt.Sprintf("%s: no report to read (not reported yet, or not readable)", key)
			return
		case err != nil:
			probs[i] = fmt.Sprintf("%s: can't read: %v", key, err)
			return
		}
		var rep Report
		err = json.NewDecoder(g.Body).Decode(&rep)
		_ = g.Body.Close()
		switch {
		case err != nil:
			probs[i] = fmt.Sprintf("%s: not a report: %v", key, err)
		case Key(rep.Account, rep.ID) != key:
			probs[i] = fmt.Sprintf("%s: says it is account %s, id %s", key, rep.Account, rep.ID)
		case rep.DisplayID != "" && (!config.ValidID(rep.DisplayID) || config.CanonicalID(rep.DisplayID) != config.CanonicalID(rep.ID)):
			probs[i] = fmt.Sprintf("%s: display_id %q does not match id %s", key, rep.DisplayID, rep.ID)
		default:
			reps[i] = &rep
		}
	})
	var out []Report
	for i := range keys {
		if reps[i] != nil {
			out = append(out, *reps[i])
		}
		if probs[i] != "" {
			problems = append(problems, probs[i])
		}
	}
	out, dupProbs := DedupeCanonicalReports(out)
	problems = append(problems, dupProbs...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Account != out[j].Account {
			return out[i].Account < out[j].Account
		}
		return out[i].ID < out[j].ID
	})
	return out, problems, nil
}

// DedupeCanonicalReports detects report files in the same account whose IDs canonicalize to the
// same setup ID (e.g. a hand-uploaded separator key alongside the canonical key). It keeps the
// canonical-keyed (or newest) report and returns warnings for the collisions.
func DedupeCanonicalReports(reports []Report) ([]Report, []string) {
	type entry struct {
		idx int
		rep Report
	}
	seen := map[string]entry{}
	var out []Report
	var problems []string
	for _, r := range reports {
		canon := config.CanonicalID(r.ID)
		ck := r.Account + "/" + canon
		if prev, ok := seen[ck]; ok {
			problems = append(problems, fmt.Sprintf("%s: duplicate canonical setup id %s (conflicts with %s)",
				Key(r.Account, r.ID), canon, Key(prev.rep.Account, prev.rep.ID)))
			// Prefer the canonically keyed report, else the newer one.
			if r.ID == canon && prev.rep.ID != canon || (r.ID == canon) == (prev.rep.ID == canon) && r.ReportedAt.After(prev.rep.ReportedAt) {
				out[prev.idx] = r
				seen[ck] = entry{idx: prev.idx, rep: r}
			}
			continue
		}
		seen[ck] = entry{idx: len(out), rep: r}
		out = append(out, r)
	}
	return out, problems
}

// listReports lists the report keys under prefix: <account>/<id>.json, not the setups' usage
// files (deeper keys) or the groups.
func listReports(ctx context.Context, r Reader, bucket, prefix string) ([]string, error) {
	var keys []string
	var token *string
	for {
		in := &s3.ListObjectsV2Input{Bucket: aws.String(bucket), ContinuationToken: token}
		if prefix != "" {
			in.Prefix = aws.String(prefix)
		}
		l, err := r.ListObjectsV2(ctx, in)
		if err != nil {
			return nil, fmt.Errorf("listing s3://%s/%s: %w", bucket, prefix, err)
		}
		for _, o := range l.Contents {
			key := aws.ToString(o.Key)
			if strings.HasSuffix(key, ".json") && strings.Count(key, "/") == 1 && !strings.HasPrefix(key, "_") { // _groups/, _accounts/: not reports
				keys = append(keys, key)
			}
		}
		if !aws.ToBool(l.IsTruncated) {
			return keys, nil
		}
		token = l.NextContinuationToken
	}
}

// Filter keeps the reports of setups in one of accounts and with one of ids; an empty list keeps
// all. IDs match on their canonical form (separators stripped), so either spelling works. An
// account or id that no report has is an error that lists the known ones.
func Filter(reports []Report, accounts, ids []string) ([]Report, error) {
	if err := checkKnown(reports, accounts, "account", func(r Report) string { return r.Account }); err != nil {
		return nil, err
	}
	canonIDs := make([]string, len(ids))
	for i, id := range ids {
		canonIDs[i] = config.CanonicalID(id)
	}
	if err := checkKnownID(reports, ids); err != nil {
		return nil, err
	}
	if len(accounts) == 0 && len(ids) == 0 {
		return reports, nil
	}
	var out []Report
	for _, r := range reports {
		if (len(accounts) == 0 || slices.Contains(accounts, r.Account)) && (len(canonIDs) == 0 || slices.Contains(canonIDs, config.CanonicalID(r.ID))) {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no setup has account %s and id %s", strings.Join(accounts, " or "), strings.Join(ids, " or "))
	}
	return out, nil
}

func checkKnownID(reports []Report, want []string) error {
	known := map[string]string{} // canonical -> display
	for _, r := range reports {
		known[config.CanonicalID(r.ID)] = r.Display()
	}
	var missing []string
	for _, w := range want {
		if _, ok := known[config.CanonicalID(w)]; !ok {
			missing = append(missing, w)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	names := make([]string, 0, len(known))
	for _, disp := range known {
		names = append(names, disp)
	}
	sort.Strings(names)
	return fmt.Errorf("no setup has id %s; known ids: %s", strings.Join(missing, ", "), strings.Join(names, ", "))
}

// HideRemoved drops uninstalled and moved setups whose last report is from before month (YYYY-MM)
// and returns the rest and how many it dropped.
func HideRemoved(reports []Report, month string) ([]Report, int) {
	var out []Report
	for _, r := range reports {
		if r.Status != StatusActive && r.Month < month {
			continue
		}
		out = append(out, r)
	}
	return out, len(reports) - len(out)
}

// checkKnown errors when a wanted value isn't any report's field, listing the known values.
func checkKnown(reports []Report, want []string, what string, field func(Report) string) error {
	known := map[string]bool{}
	for _, r := range reports {
		known[field(r)] = true
	}
	var missing []string
	for _, w := range want {
		if !known[w] {
			missing = append(missing, w)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	names := make([]string, 0, len(known))
	for k := range known {
		names = append(names, k)
	}
	sort.Strings(names)
	return fmt.Errorf("no setup has %s %s; known %ss: %s", what, strings.Join(missing, ", "), what, strings.Join(names, ", "))
}

// Sort orders for SortReports.
var SortOrders = []string{"spend", "set-up", "onboarded", "forecast"}

// SortReports orders reports by spend (the default), set-up or onboarded users, or forecast (from
// stats, by Key; a setup without one last), highest first, then by account and id.
func SortReports(reports []Report, by string, stats map[string]SetupStats) error {
	var key func(Report) float64
	switch by {
	case "forecast":
		key = func(r Report) float64 {
			if f := stats[Key(r.Account, r.ID)].ForecastUSD; f != nil {
				return *f
			}
			return -1
		}
	case "", "spend":
		key = func(r Report) float64 { return r.SpendUSD }
	case "set-up":
		key = func(r Report) float64 { return float64(r.Users.SetUp) }
	case "onboarded":
		key = func(r Report) float64 { return float64(r.Users.Onboarded) }
	default:
		return fmt.Errorf("--sort must be one of %s (got %q)", strings.Join(SortOrders, ", "), by)
	}
	sort.SliceStable(reports, func(i, j int) bool {
		if key != nil && key(reports[i]) != key(reports[j]) {
			return key(reports[i]) > key(reports[j])
		}
		if reports[i].Account != reports[j].Account {
			return reports[i].Account < reports[j].Account
		}
		return reports[i].ID < reports[j].ID
	})
	return nil
}
