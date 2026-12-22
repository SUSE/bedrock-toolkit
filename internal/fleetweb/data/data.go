// Package data turns the store into the reports the web app shows, and limits them to what the
// signed-in admin may see. It reuses internal/fleet, so the app's numbers are the CLI's.
package data

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
)

// Snapshot is the whole fleet at one generation of the store.
type Snapshot struct {
	Generation int64
	LoadedAt   time.Time
	// Reports are sorted by account and ID, Groups by name, Accounts by account.
	Reports             []fleet.Report
	Groups              []fleet.Group
	Accounts            []fleet.AccountAdmin
	DefaultAccountRoles []string
	// Usage is month -> fleet.Key(account, id) -> the setup's usage file.
	Usage map[string]map[string]*usage.FleetUsage
	// Problems are the objects that aren't valid, as "key: why".
	Problems []string
	// Updated is when the newest object was written to the bucket.
	Updated time.Time
}

// Build makes a snapshot of the store's objects.
func Build(objs []store.Object, gen int64, now time.Time) *Snapshot {
	s := &Snapshot{Generation: gen, LoadedAt: now.UTC(), Usage: map[string]map[string]*usage.FleetUsage{}}
	bad := func(o store.Object, err error) { s.Problems = append(s.Problems, fmt.Sprintf("%s: %v", o.Key, err)) }
	for _, o := range objs {
		if o.LastModified.After(s.Updated) {
			s.Updated = o.LastModified
		}
		switch o.Kind {
		case store.KindReport:
			var r fleet.Report
			if err := json.Unmarshal(o.Body, &r); err != nil {
				bad(o, err)
				continue
			}
			if r.DisplayID != "" && (!config.ValidID(r.DisplayID) || config.CanonicalID(r.DisplayID) != config.CanonicalID(r.ID)) {
				bad(o, fmt.Errorf("display_id %q does not match id %s", r.DisplayID, r.ID))
				continue
			}
			s.Reports = append(s.Reports, r)
		case store.KindGroup:
			var g fleet.Group
			if err := json.Unmarshal(o.Body, &g); err != nil {
				bad(o, err)
				continue
			}
			g.Normalize()
			s.Groups = append(s.Groups, g)
		case store.KindAccount:
			var a fleet.AccountAdmin
			if err := json.Unmarshal(o.Body, &a); err != nil {
				bad(o, err)
				continue
			}
			a.Normalize()
			s.Accounts = append(s.Accounts, a)
		case store.KindAccountDefaults:
			var d fleet.AccountDefaults
			if err := json.Unmarshal(o.Body, &d); err != nil {
				bad(o, err)
				continue
			}
			if err := d.Check(); err != nil {
				bad(o, err)
				continue
			}
			d.Normalize()
			s.DefaultAccountRoles = d.Roles
		case store.KindUsage:
			var u usage.FleetUsage
			if err := json.Unmarshal(o.Body, &u); err != nil {
				bad(o, err)
				continue
			}
			u.Written = o.LastModified
			if s.Usage[u.Month] == nil {
				s.Usage[u.Month] = map[string]*usage.FleetUsage{}
			}
			s.Usage[u.Month][fleet.Key(u.Account, u.ID)] = &u
		case store.KindInvalid:
			s.Problems = append(s.Problems, o.Key+": "+string(o.Body))
		}
	}
	var dupProbs []string
	s.Reports, dupProbs = fleet.DedupeCanonicalReports(s.Reports)
	s.Problems = append(s.Problems, dupProbs...)
	sort.Slice(s.Reports, func(i, j int) bool {
		if s.Reports[i].Account != s.Reports[j].Account {
			return s.Reports[i].Account < s.Reports[j].Account
		}
		return s.Reports[i].ID < s.Reports[j].ID
	})
	// Like fleet report, a report's spend is its setup's tracked spend when the usage file of the
	// report's month is fresh, so the pages show the CLI's numbers.
	own := map[string]*usage.FleetUsage{}
	for _, r := range s.Reports {
		k := fleet.Key(r.Account, r.ID)
		if u := s.Usage[r.Month][k]; u != nil {
			own[k] = u
		}
	}
	fleet.UseTrackedSpend(s.Reports, own)
	sort.Slice(s.Groups, func(i, j int) bool { return s.Groups[i].Name < s.Groups[j].Name })
	sort.Slice(s.Accounts, func(i, j int) bool { return s.Accounts[i].Account < s.Accounts[j].Account })
	sort.Strings(s.Problems)
	return s
}

// Access is what a signed-in person may see: the whole fleet, or the setups of some groups and of
// some accounts or single setups (an account admin's), the union of both. Self is a Bedrock user's
// own row, for My usage only; it never widens a View.
type Access struct {
	Global bool
	Groups []string
	// Accounts are account admin grants in the member syntax: "111122223333" (every setup of the
	// account) or "111122223333/dev" (one setup).
	Accounts []string
	// SetupAdmins are setup-level admin grants ("111122223333/dev") recorded in a setup's report
	// by bedrock-admin apply. They authorize setup view (bedrock-admin web login) and legacy
	// sessions, but not fleet view (bedrock-fleet web login).
	SetupAdmins []string
	// Self is the caller's own setup (fleet.Key) and personal role, for a caller signed in with a
	// personal role bedrock-user-<id>-<name> of a reporting setup in the same account.
	Self Self
}

// Self is a Bedrock user: their setup and personal role.
type Self struct{ Account, ID, DisplayID, Role string }

// Display returns DisplayID when set, else ID.
func (s Self) Display() string {
	if s.DisplayID != "" {
		return s.DisplayID
	}
	return s.ID
}

// Admin reports whether the person may see any setup's admin pages.
func (a Access) Admin() bool {
	return a.Global || len(a.Groups) > 0 || len(a.Accounts) > 0 || len(a.SetupAdmins) > 0
}

// Any reports whether the person may see anything: admin pages or their own usage.
func (a Access) Any() bool { return a.Admin() || a.Self.Role != "" }

// Roles is the access for logs and the page: "global", "group:eng,ops", "account:444455556666",
// "setup:111122223333/dev", "group:eng;account:111122223333", "user:111122223333/dev" or "none".
func (a Access) Roles() string {
	if a.Global {
		return "global"
	}
	var out []string
	if len(a.Groups) > 0 {
		out = append(out, "group:"+strings.Join(a.Groups, ","))
	}
	var accts, setups []string
	for _, s := range a.Accounts {
		if strings.Contains(s, "/") {
			setups = append(setups, s)
		} else {
			accts = append(accts, s)
		}
	}
	for _, s := range a.SetupAdmins {
		if !slices.Contains(setups, s) {
			setups = append(setups, s)
		}
	}
	if len(accts) > 0 {
		out = append(out, "account:"+strings.Join(accts, ","))
	}
	if len(setups) > 0 {
		out = append(out, "setup:"+strings.Join(setups, ","))
	}
	if a.Self.Role != "" {
		out = append(out, "user:"+a.Self.Account+"/"+a.Self.ID)
	}
	if len(out) == 0 {
		return "none"
	}
	return strings.Join(out, ";")
}

// Resolve maps an AWS caller to access: global when it matches one of globalRoles, otherwise every
// fleet group whose readers match it, every account (or single setup) whose admin roles match it
// (falling back to defaultAccountRoles for reporting accounts without an explicit account mapping),
// every reporting setup whose report admin_roles match it in the same account, and its own usage
// when it is a personal role of a reporting setup in its account. It is resolved on every request
// against the current groups, accounts and reports, so a removed mapping takes effect at once.
func Resolve(c fleet.Caller, globalRoles []string, groups []fleet.Group, accounts []fleet.AccountAdmin, reports []fleet.Report, defaultAccountRoles []string) Access {
	var a Access
	for _, g := range Explain(c, globalRoles, groups, accounts, reports, defaultAccountRoles) {
		switch g.Tier {
		case TierGlobal:
			return Access{Global: true}
		case TierGroup:
			a.Groups = append(a.Groups, g.Scope)
		case TierAccount, TierSetup:
			a.Accounts = append(a.Accounts, g.Scope)
		case TierSetupAdmin:
			a.SetupAdmins = append(a.SetupAdmins, g.Scope)
		case TierUser:
			id := strings.TrimPrefix(g.Scope, c.Account+"/")
			disp := ""
			for _, r := range reports {
				if r.Account == c.Account && r.ID == id {
					disp = r.DisplayID
					break
				}
			}
			a.Self = Self{Account: c.Account, ID: id, DisplayID: disp, Role: c.Name}
		}
	}
	return a
}

// Tiers of a Grant.
const (
	TierGlobal     = "global"
	TierGroup      = "group"
	TierAccount    = "account"
	TierSetup      = "setup"
	TierSetupAdmin = "setup-admin"
	TierUser       = "user"
)

// Grant is one reason a caller has access: the tier, what it covers and the mapping that matched.
type Grant struct {
	Tier string
	// Scope is the group name for a group, the account for an account, account/id for a setup,
	// apply-recorded setup admin, or a Bedrock user's own setup, and "" for global.
	Scope string
	// Rule is the role mapping that matched: a global role, a group's reader, an account's or a
	// setup's admin role, a default account role pattern (when Default is true), a report
	// admin_roles ARN (TierSetupAdmin); for a Bedrock user, the personal role name prefix
	// (bedrock-user-<id>-).
	Rule string
	// Default is true when TierAccount was granted via DefaultAccountRoles rather than an explicit
	// per-account mapping.
	Default bool
}

// Explain is why the caller has the access Resolve gives it, one Grant per group, account, setup,
// apply-recorded setup admin, and own setup, in Resolve's order. A global admin has one Grant: it
// covers everything.
func Explain(c fleet.Caller, globalRoles []string, groups []fleet.Group, accounts []fleet.AccountAdmin, reports []fleet.Report, defaultAccountRoles []string) []Grant {
	if r := fleet.MatchingRole(globalRoles, c); r != "" {
		return []Grant{{Tier: TierGlobal, Rule: r}}
	}
	var out []Grant
	for _, g := range groups {
		if r := fleet.MatchingRole(g.Readers, c); r != "" {
			out = append(out, Grant{Tier: TierGroup, Scope: g.Name, Rule: r})
		}
	}
	hasExplicit := false
	for _, m := range accounts {
		if m.Account == c.Account {
			hasExplicit = true
		}
		for _, t := range m.Matches(c) {
			tier := TierAccount
			if strings.Contains(t.Target, "/") {
				tier = TierSetup
			}
			out = append(out, Grant{Tier: tier, Scope: t.Target, Rule: t.Role})
		}
	}
	if c.Kind == "role" {
		var ids []string
		for _, r := range reports {
			if r.Account == c.Account {
				ids = append(ids, r.ID)
			}
		}
		if !hasExplicit && len(ids) > 0 && len(defaultAccountRoles) > 0 {
			if pat := (fleet.AccountDefaults{Roles: defaultAccountRoles}).MatchingRole(c); pat != "" {
				out = append(out, Grant{Tier: TierAccount, Scope: c.Account, Rule: pat, Default: true})
			}
		}
		for _, r := range reports {
			if matched := fleet.MatchAdminRole(r.AdminRoles, r.Account, c); matched != "" {
				out = append(out, Grant{Tier: TierSetupAdmin, Scope: r.Account + "/" + r.ID, Rule: matched})
			}
		}
		if id := fleet.PersonalSetup(c.Name, ids); id != "" {
			out = append(out, Grant{Tier: TierUser, Scope: c.Account + "/" + id, Rule: policy.UserRoleName(id, "")})
		}
	} else {
		for _, r := range reports {
			if matched := fleet.MatchAdminRole(r.AdminRoles, r.Account, c); matched != "" {
				out = append(out, Grant{Tier: TierSetupAdmin, Scope: r.Account + "/" + r.ID, Rule: matched})
			}
		}
	}
	return out
}

// groupMembers collects all member targets (account or account/id) from the caller's allowed groups.
func groupMembers(groups []fleet.Group, allowed []string) []string {
	var out []string
	for _, g := range groups {
		if !slices.Contains(allowed, g.Name) {
			continue
		}
		out = append(out, g.Members...)
	}
	return out
}

// Narrow intersects a caller's resolved Access with the unsigned session View requested by the CLI.
// It can only narrow access, never widen it. An empty View (from an older CLI) returns a unchanged.
// For ViewSetup, access is allowed only by global admin, a group whose members cover the setup, an
// explicit single-setup mapping (account set <account>/<id>), or an apply-recorded setup-admin
// grant (TierSetupAdmin); whole-account grants (explicit or default) are denied with a hint to use
// bedrock-fleet web login. For ViewFleet, global, group and account admins are served while
// apply-only setup admins and personal Bedrock user roles are denied with hints to their commands.
// When a caller has some access in the fleet that does not satisfy v, Narrow returns an empty
// Access and a user-facing denial message naming the right command (never falling back to a broader
// view). When the caller had no access at all, it returns empty Access and "".
func Narrow(a Access, c fleet.Caller, groups []fleet.Group, v weblogin.View) (Access, string) {
	if v.Empty() {
		return a, ""
	}
	gm := groupMembers(groups, a.Groups)
	switch v.Kind {
	case weblogin.ViewSetup:
		target := v.Account + "/" + config.CanonicalID(v.ID)
		covered := func(t string) bool { return fleet.ContainsSetup(t, v.Account, v.ID) }
		singleSetup := func(t string) bool { return strings.Contains(t, "/") && covered(t) }
		if a.Global || slices.ContainsFunc(gm, covered) || slices.ContainsFunc(a.Accounts, singleSetup) || slices.ContainsFunc(a.SetupAdmins, covered) {
			return Access{Accounts: []string{target}}, ""
		}
		wholeAccount := func(t string) bool { return !strings.Contains(t, "/") && covered(t) }
		switch {
		case slices.ContainsFunc(a.Accounts, wholeAccount):
			return Access{}, "Whole-account access uses the fleet, group and account admin view, not setup view. Run bedrock-fleet web login instead."
		case len(a.Groups) > 0 || len(a.Accounts) > 0:
			return Access{}, fmt.Sprintf("This role does not have setup-admin access to setup %s/%s. Run bedrock-fleet web login for the setups you oversee.", v.Account, v.ID)
		case len(a.SetupAdmins) > 0:
			return Access{}, fmt.Sprintf("This role does not have setup-admin access to setup %s/%s. Run bedrock-admin apply for this setup, or run bedrock-admin web login in a setup directory you manage.", v.Account, v.ID)
		case a.Self.Role != "":
			return Access{}, fmt.Sprintf("This role is a Bedrock user role, not an admin of setup %s/%s. Run bedrock web login instead.", v.Account, v.ID)
		default:
			return Access{}, ""
		}
	case weblogin.ViewFleet:
		if a.Global {
			return Access{Global: true}, ""
		}
		if len(a.Groups) > 0 || len(a.Accounts) > 0 {
			return Access{Groups: a.Groups, Accounts: a.Accounts}, ""
		}
		if len(a.SetupAdmins) > 0 {
			return Access{}, "This role only has setup-admin access (from bedrock-admin apply), not fleet, group or account access. Run bedrock-admin web login in your setup's directory instead."
		}
		if a.Self.Role != "" {
			return Access{}, "This role is a Bedrock user role, not a fleet, group or account admin. Run bedrock web login instead."
		}
		return Access{}, ""
	case weblogin.ViewUser:
		if a.Self.Role != "" {
			return Access{Self: a.Self}, ""
		}
		if a.Global || len(a.Groups) > 0 || len(a.Accounts) > 0 {
			return Access{}, "This role is an admin role, not a Bedrock user personal role. Run bedrock-fleet web login instead."
		}
		if len(a.SetupAdmins) > 0 {
			return Access{}, "This role is a setup admin role, not a Bedrock user personal role. Run bedrock-admin web login in your setup's directory instead."
		}
		return Access{}, ""
	default:
		return Access{}, fmt.Sprintf("Unknown view %q.", v.Kind)
	}
}

// NarrowGrants keeps only the grants from Explain that authorize the session View v.
func NarrowGrants(grants []Grant, groups []fleet.Group, v weblogin.View) []Grant {
	if v.Empty() {
		return grants
	}
	byName := make(map[string]fleet.Group, len(groups))
	for _, g := range groups {
		byName[g.Name] = g
	}
	var out []Grant
	for _, g := range grants {
		switch v.Kind {
		case weblogin.ViewSetup:
			switch g.Tier {
			case TierGlobal:
				out = append(out, g)
			case TierSetup, TierSetupAdmin:
				if fleet.ContainsSetup(g.Scope, v.Account, v.ID) {
					out = append(out, g)
				}
			case TierGroup:
				if grp, ok := byName[g.Scope]; ok && slices.ContainsFunc(grp.Members, func(m string) bool {
					return fleet.ContainsSetup(m, v.Account, v.ID)
				}) {
					out = append(out, g)
				}
			}
		case weblogin.ViewFleet:
			if g.Tier == TierGlobal || g.Tier == TierGroup || g.Tier == TierAccount || g.Tier == TierSetup {
				out = append(out, g)
			}
		case weblogin.ViewUser:
			if g.Tier == TierUser {
				out = append(out, g)
			}
		}
	}
	return out
}

// View is the part of a snapshot an admin may see. Every page is built from a View, never from
// the Snapshot, so no page can show more than the admin's scope.
// Own is each report's usage file of the report's month, keyed like Usage's months: what
// fleet.OwnUsage reads.
func (v *View) Own() map[string]*usage.FleetUsage {
	out := map[string]*usage.FleetUsage{}
	for _, r := range v.Reports {
		if u := v.Usage[r.Month][fleet.Key(r.Account, r.ID)]; u != nil {
			out[fleet.Key(r.Account, r.ID)] = u
		}
	}
	return out
}

type View struct {
	Access  Access
	Reports []fleet.Report
	Groups  []fleet.Group
	// Accounts are the account admin mappings: all of them for a global admin; otherwise only the
	// account and name of those that grant the admin something (no roles, no other setups).
	Accounts []fleet.AccountAdmin
	// DefaultAccountRoles are the central default account-admin role patterns (global admins only).
	DefaultAccountRoles []string
	Usage               map[string]map[string]*usage.FleetUsage
	Problems            []string
	Updated             time.Time
	LoadedAt            time.Time
}

// For returns what a may see: everything for a global admin; otherwise the setups of their groups
// and of their account grants (each once), only those groups, and only those accounts' names. Ingest
// problems are for global admins only.
func (s *Snapshot) For(a Access) *View {
	v := &View{Access: a, Updated: s.Updated, LoadedAt: s.LoadedAt}
	if a.Global {
		v.Reports, v.Groups, v.Accounts, v.DefaultAccountRoles, v.Usage, v.Problems = s.Reports, s.Groups, s.Accounts, s.DefaultAccountRoles, s.Usage, s.Problems
		return v
	}
	seen := map[string]bool{}
	keep := func(r fleet.Report, keepAppliedBy bool) {
		if k := fleet.Key(r.Account, r.ID); !seen[k] {
			seen[k] = true
			if !keepAppliedBy {
				r.AppliedBy = nil
			}
			// Config snapshots are visible to global fleet admins only.
			r.Config = nil
			v.Reports = append(v.Reports, r)
		}
	}
	for _, g := range s.Groups {
		if !slices.Contains(a.Groups, g.Name) {
			continue
		}
		v.Groups = append(v.Groups, g)
		for _, r := range g.Keep(s.Reports) {
			keep(r, true)
		}
	}
	for _, m := range s.Accounts {
		matchesAcct := func(t string) bool { return t == m.Account || strings.HasPrefix(t, m.Account+"/") }
		if slices.ContainsFunc(a.Accounts, matchesAcct) || slices.ContainsFunc(a.SetupAdmins, matchesAcct) {
			v.Accounts = append(v.Accounts, fleet.AccountAdmin{Schema: m.Schema, Account: m.Account, Name: m.Name})
		}
	}
	for _, r := range s.Reports {
		matchesReport := func(t string) bool { return fleet.ContainsSetup(t, r.Account, r.ID) }
		if slices.ContainsFunc(a.Accounts, matchesReport) || slices.ContainsFunc(a.SetupAdmins, matchesReport) {
			keep(r, false)
		}
	}
	sort.Slice(v.Reports, func(i, j int) bool {
		if v.Reports[i].Account != v.Reports[j].Account {
			return v.Reports[i].Account < v.Reports[j].Account
		}
		return v.Reports[i].ID < v.Reports[j].ID
	})
	v.Usage = map[string]map[string]*usage.FleetUsage{}
	for m, us := range s.Usage {
		for k, u := range us {
			if seen[k] {
				if v.Usage[m] == nil {
					v.Usage[m] = map[string]*usage.FleetUsage{}
				}
				v.Usage[m][k] = u
			}
		}
	}
	return v
}

// Months is how many months of usage files are loaded, this one included.
const Months = 24

// Loader keeps the current snapshot, reloading it when the store's generation changes.
type Loader struct {
	Store interface {
		Generation(ctx context.Context) (int64, error)
		Load(ctx context.Context, fromMonth string) ([]store.Object, error)
	}
	// Interval is how often the generation is checked (default 15s).
	Interval time.Duration
	Log      *slog.Logger
	// Now is the clock that picks the months to load; nil means time.Now.
	Now func() time.Time

	cur  atomic.Pointer[Snapshot]
	mu   sync.Mutex
	err  error
	kick chan struct{}
	once sync.Once
}

func (l *Loader) init() { l.once.Do(func() { l.kick = make(chan struct{}, 1) }) }

// Current is the latest snapshot, or nil before the first load. When the store fails, it stays the
// last one loaded.
func (l *Loader) Current() *Snapshot { return l.cur.Load() }

// Err is the last load's error, or nil.
func (l *Loader) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

// Kick asks for a reload now, after this replica changed the store.
func (l *Loader) Kick() {
	l.init()
	select {
	case l.kick <- struct{}{}:
	default:
	}
}

// Load reloads the snapshot if the store's generation changed.
func (l *Loader) Load(ctx context.Context) error {
	err := l.load(ctx)
	l.mu.Lock()
	l.err = err
	l.mu.Unlock()
	if err != nil && l.Log != nil {
		l.Log.Warn("can't load the reports; serving the last ones", "error", err)
	}
	return err
}

func (l *Loader) load(ctx context.Context) error {
	gen, err := l.Store.Generation(ctx)
	if err != nil {
		return fmt.Errorf("reading the store: %w", err)
	}
	if cur := l.cur.Load(); cur != nil && cur.Generation == gen {
		return nil
	}
	now := time.Now().UTC()
	if l.Now != nil {
		now = l.Now().UTC()
	}
	from := fleet.LastMonths(now.Format("2006-01"), Months)[0]
	objs, err := l.Store.Load(ctx, from)
	if err != nil {
		return fmt.Errorf("reading the store: %w", err)
	}
	l.cur.Store(Build(objs, gen, now))
	return nil
}

// Run loads at once, then reloads every Interval, or at once after Kick, until ctx ends.
func (l *Loader) Run(ctx context.Context) {
	l.init()
	interval := l.Interval
	if interval <= 0 {
		interval = 15 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	_ = l.Load(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-l.kick:
		}
		_ = l.Load(ctx)
	}
}
