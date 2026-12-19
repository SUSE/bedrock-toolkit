package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/auth"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/data"
	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
)

// profilePage is Your profile: the AWS identity the person signed in with, and why it has the
// access it has. It shows only the signed-in person's own identity, never credentials.
type profilePage struct {
	// ARN is what STS returned at sign-in: the assumed-role, IAM user or root ARN.
	ARN string
	// Account is the account ID with its fleet name when the fleet knows one.
	Account string
	// Kind is "IAM role", "IAM user" or "Account root".
	Kind string
	// Name is the role or user name; PermissionSet the IAM Identity Center permission set of an
	// SSO role; Session the role session name.
	Name, PermissionSet, Session string
	// MatchARN is the ARN that role mappings are compared with (the role's IAM ARN).
	MatchARN string
	SignedIn string
	Expires  string
	// ExpiresIn is the time left, rounded: "7 h 12 min".
	ExpiresIn string
	// View is the session's narrowed view label when set at sign-in (empty for legacy CLIs).
	View string
	// ViewDeny is the denial reason when the caller has access elsewhere but not for View.
	ViewDeny string
	Grants   []grantRow
	// Personal: the role looks like a personal Bedrock role (for the no-access hint).
	Personal bool
}

// grantRow is one line of the access explanation.
type grantRow struct {
	// Tier is the access level, as the sidebar names it: "Global admin", "Group admin", ...
	Tier string
	// Scope is what it covers; Href links to it ("" for none).
	Scope, Href string
	// Rule is the mapping that matched; Where is where that mapping is kept.
	Rule, Where string
}

// profile is Your profile, for everyone signed in, also without access: it is where people find
// what to send an admin, and admins see why they may or may not see a setup.
func (s *Server) profile(w http.ResponseWriter, r *http.Request) {
	p, snap, access, ok := s.signedIn(w, r, false)
	if !ok {
		return
	}
	now := s.Now().UTC()
	c := p.Caller()
	names := s.names()
	allGrants := data.Explain(c, s.GlobalRoles, snap.Groups, snap.Accounts, snap.Reports, snap.DefaultAccountRoles)
	grants := data.NarrowGrants(allGrants, snap.Groups, p.View)
	pp := profileOf(p, c, grants, names, now)
	if !p.View.Empty() {
		pp.View = viewLabel(p.View, names)
		if !access.Any() {
			base := data.Resolve(c, s.GlobalRoles, snap.Groups, snap.Accounts, snap.Reports, snap.DefaultAccountRoles)
			_, pp.ViewDeny = data.Narrow(base, c, snap.Groups, p.View)
		}
	}
	var pg page
	if access.Any() {
		pg = s.page(p, snap.For(access), query{By: "setup"}, now)
		if !access.Admin() {
			pg.Setups, pg.Attention, pg.Problems = 0, nil, nil
		}
	} else {
		pg = page{CSRF: p.CSRF, Origin: s.Auth.Origin(), Version: s.Version}
	}
	pg.Title, pg.Nav = "Your profile", "profile"
	pg.Crumbs = nil
	pg.Profile = pp
	s.render(w, r, http.StatusOK, "profile.html", pg)
}

// profileOf builds the page from the session and the grants that data.Explain found.
func profileOf(p *auth.Principal, c fleet.Caller, grants []data.Grant, names map[string]string, now time.Time) *profilePage {
	pp := &profilePage{ARN: p.ARN, Account: accountLabel(names, c.Account), Name: c.Name, Session: c.Session,
		PermissionSet: c.PermissionSet(), MatchARN: c.ARN, Personal: strings.HasPrefix(c.Name, "bedrock-user-")}
	switch c.Kind {
	case "role":
		pp.Kind = "IAM role"
	case "user":
		pp.Kind = "IAM user"
	case "root":
		pp.Kind, pp.Name = "Account root", ""
	}
	if p.IssuedAt > 0 {
		pp.SignedIn = time.Unix(p.IssuedAt, 0).UTC().Format("2006-01-02 15:04 UTC")
	}
	exp := time.Unix(p.Expires, 0).UTC()
	pp.Expires, pp.ExpiresIn = exp.Format("2006-01-02 15:04 UTC"), left(exp.Sub(now))
	for _, g := range grants {
		pp.Grants = append(pp.Grants, grantOf(g, names))
	}
	return pp
}

// grantOf words one grant for the page.
func grantOf(g data.Grant, names map[string]string) grantRow {
	switch g.Tier {
	case data.TierGlobal:
		return grantRow{Tier: "Global admin", Scope: "The whole fleet", Href: "/", Rule: g.Rule, Where: "the app's global admin roles"}
	case data.TierGroup:
		return grantRow{Tier: "Group admin", Scope: "Group " + g.Scope, Href: "/?group=" + url.QueryEscape(g.Scope), Rule: g.Rule,
			Where: "a reader of group " + g.Scope}
	case data.TierAccount:
		where := "an admin role of account " + g.Scope
		if g.Default {
			where = "a default account admin role"
		}
		return grantRow{Tier: "Account admin", Scope: "Every setup in " + accountLabel(names, g.Scope), Href: "/setups?account=" + url.QueryEscape(g.Scope),
			Rule: g.Rule, Where: where}
	case data.TierSetup:
		acct, id, _ := strings.Cut(g.Scope, "/")
		return grantRow{Tier: "Setup admin", Scope: "Setup " + id + " in " + accountLabel(names, acct), Href: "/setups/" + acct + "/" + id,
			Rule: g.Rule, Where: "an admin role of setup " + g.Scope}
	case data.TierSetupAdmin:
		acct, id, _ := strings.Cut(g.Scope, "/")
		return grantRow{Tier: "Setup admin (from apply)", Scope: "Setup " + id + " in " + accountLabel(names, acct), Href: "/setups/" + acct + "/" + id,
			Rule: g.Rule, Where: "recorded by bedrock-admin apply for setup " + g.Scope}
	case data.TierUser:
		_, id, _ := strings.Cut(g.Scope, "/")
		return grantRow{Tier: "Bedrock user", Scope: "Your own usage in setup " + id, Href: "/me", Rule: g.Rule + "*",
			Where: "the personal role name of setup " + id}
	}
	return grantRow{Tier: g.Tier, Scope: g.Scope, Rule: g.Rule}
}

// viewLabel describes a session's narrowed weblogin.View for Your profile.
func viewLabel(v weblogin.View, names map[string]string) string {
	switch v.Kind {
	case weblogin.ViewSetup:
		return fmt.Sprintf("Setup %s in %s (bedrock-admin web login)", v.ID, accountLabel(names, v.Account))
	case weblogin.ViewFleet:
		return "Fleet, group and account admin view (bedrock-fleet web login)"
	case weblogin.ViewUser:
		return "Personal usage view (bedrock web login)"
	default:
		return v.String()
	}
}

// left is a duration for people: "7 h 12 min", "3 min", "expired".
func left(d time.Duration) string {
	switch {
	case d <= 0:
		return "expired"
	case d < time.Minute:
		return "less than a minute"
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	}
	h, m := int(d.Hours()), int(d.Minutes())%60
	if m == 0 {
		return fmt.Sprintf("%d h", h)
	}
	return fmt.Sprintf("%d h %d min", h, m)
}
