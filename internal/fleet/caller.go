package fleet

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// Caller is an AWS identity that sts:GetCallerIdentity confirmed: who signed in to the web app.
type Caller struct {
	Partition string
	Account   string
	// ARN is what mappings match: arn:<partition>:iam::<account>:role/<name> for an assumed role
	// (the role's path dropped, as the assumed-role ARN doesn't carry it), the user ARN for an IAM
	// user, or arn:<partition>:iam::<account>:root.
	ARN string
	// Kind is "role", "user" or "root".
	Kind string
	// Name is the role or user name.
	Name string
	// Session is the role session name (often the person's email with SSO); empty otherwise.
	Session string
}

// Display is who the caller is, for the page and the audit log: the session name, else the role or
// user name.
func (c Caller) Display() string {
	if c.Session != "" {
		return c.Session
	}
	if c.Kind == "root" {
		return "root (" + c.Account + ")"
	}
	return c.Name
}

var (
	ssoRoleRe = regexp.MustCompile(`^AWSReservedSSO_(.+)_[0-9a-f]+$`)
	callerRe  = regexp.MustCompile(`^arn:(aws(?:-[a-z]+)*):(sts|iam)::(\d{12}):(.+)$`)
	nameRe    = regexp.MustCompile(`^[\w+=,.@-]{1,128}$`)
	pathRe    = regexp.MustCompile(`^(?:/[\x21-\x7e]+?)*/$`)
)

// PermissionSet is the IAM Identity Center permission set of a role that SSO created
// (AWSReservedSSO_<permission set>_<hash>), else "".
func (c Caller) PermissionSet() string {
	if c.Kind != "role" {
		return ""
	}
	if m := ssoRoleRe.FindStringSubmatch(c.Name); m != nil {
		return m[1]
	}
	return ""
}

// ParseCaller reads the Arn that sts:GetCallerIdentity returned: an assumed role
// (arn:aws:sts::<account>:assumed-role/<role>/<session>), an IAM user
// (arn:aws:iam::<account>:user/<path>/<name>) or the account root. Federated users aren't
// supported.
func ParseCaller(arn string) (Caller, error) {
	m := callerRe.FindStringSubmatch(arn)
	if m == nil {
		return Caller{}, fmt.Errorf("%q isn't an IAM or STS ARN", arn)
	}
	c := Caller{Partition: m[1], Account: m[3]}
	iam := "arn:" + c.Partition + ":iam::" + c.Account + ":"
	switch rest := m[4]; {
	case m[2] == "sts" && strings.HasPrefix(rest, "assumed-role/"):
		role, session, ok := strings.Cut(strings.TrimPrefix(rest, "assumed-role/"), "/")
		if !ok || !nameRe.MatchString(role) || !nameRe.MatchString(session) {
			return Caller{}, fmt.Errorf("%q: not an assumed-role ARN", arn)
		}
		c.Kind, c.Name, c.Session, c.ARN = "role", role, session, iam+"role/"+role
	case m[2] == "iam" && strings.HasPrefix(rest, "user/"):
		p := strings.TrimPrefix(rest, "user/")
		c.Name = p[strings.LastIndex(p, "/")+1:]
		if !nameRe.MatchString(c.Name) {
			return Caller{}, fmt.Errorf("%q: not an IAM user ARN", arn)
		}
		c.Kind, c.ARN = "user", "arn:"+c.Partition+":iam::"+c.Account+":"+rest
	case m[2] == "iam" && rest == "root":
		c.Kind, c.ARN = "root", iam+"root"
	default:
		return Caller{}, fmt.Errorf("%q: sign in with an IAM role or user", arn)
	}
	return c, nil
}

// rolePattern is a parsed role mapping: an IAM role, user or root ARN; a role's name may hold *.
type rolePattern struct {
	partition, account, kind, name string
}

var patternRe = regexp.MustCompile(`^arn:(aws(?:-[a-z]+)*):iam::(\d{12}):(root|role/[^*]*?|user/.*?)([^/]*)$`)

func parseRolePattern(p string) (rolePattern, error) {
	bad := fmt.Errorf("role %q: use an IAM role ARN (arn:aws:iam::<account>:role/<name>; * in the name matches any characters), an IAM user ARN or a root ARN", p)
	m := patternRe.FindStringSubmatch(p)
	if m == nil {
		return rolePattern{}, bad
	}
	r := rolePattern{partition: m[1], account: m[2], name: m[4]}
	switch kind := m[3]; {
	case kind == "root":
		if r.name != "" {
			return rolePattern{}, bad
		}
		r.kind = "root"
	case strings.HasPrefix(kind, "role/"), strings.HasPrefix(kind, "user/"):
		r.kind = kind[:4]
		path := strings.TrimPrefix(kind, r.kind)
		if !pathRe.MatchString(path) || strings.Contains(path, "*") {
			return rolePattern{}, bad
		}
		if !nameRe.MatchString(strings.ReplaceAll(r.name, "*", "x")) || (r.kind == "user" && strings.Contains(r.name, "*")) {
			return rolePattern{}, bad
		}
	default:
		return rolePattern{}, bad
	}
	return r, nil
}

// CheckRole checks a role mapping: an IAM role ARN whose name may hold * (any characters,
// including none, within the name only), an IAM user ARN, or an account root ARN.
func CheckRole(p string) error {
	_, err := parseRolePattern(p)
	return err
}

// RoleAccount is the account of a valid role mapping.
func RoleAccount(p string) string {
	r, _ := parseRolePattern(p)
	return r.account
}

// MatchRole reports whether the caller matches the role mapping p: the same partition and account,
// and the same kind and name. A role's path isn't compared, since role names are unique in an
// account; * in a role name matches any characters. A root mapping matches only the root user.
func MatchRole(p string, c Caller) bool {
	r, err := parseRolePattern(p)
	if err != nil || r.partition != c.Partition || r.account != c.Account || r.kind != c.Kind {
		return false
	}
	return r.kind == "root" || glob(r.name, c.Name)
}

// MatchAnyRole reports whether the caller matches one of the mappings.
func MatchAnyRole(ps []string, c Caller) bool { return MatchingRole(ps, c) != "" }

// MatchingRole is the first of the mappings that the caller matches, or "".
func MatchingRole(ps []string, c Caller) string {
	for _, p := range ps {
		if MatchRole(p, c) {
			return p
		}
	}
	return ""
}

// glob matches s against pattern, where * matches any run of characters.
func glob(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, p := range parts[1 : len(parts)-1] {
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return len(s) >= len(last) && strings.HasSuffix(s, last)
}

// PersonalSetup is the setup ID of a personal role name (bedrock-user-<id>-<name>), checked
// against the setup IDs of the caller's account; "" for any other role. When IDs overlap
// (dev and dev2), the longest that fits wins.
func PersonalSetup(role string, ids []string) string {
	best := ""
	for _, id := range ids {
		if strings.HasPrefix(role, policy.UserRoleName(id, "")) && len(role) > len(policy.UserRoleName(id, "")) && len(id) > len(best) {
			best = id
		}
	}
	return best
}

// MaxAdminRoles is the maximum number of recent apply caller ARNs kept in a report's admin_roles.
const MaxAdminRoles = 5

// CheckAdminRole validates an exact IAM role or user ARN recorded in a report's admin_roles:
// no root ARNs and no wildcards.
func CheckAdminRole(p string) error {
	r, err := parseRolePattern(p)
	if err != nil {
		return err
	}
	if r.kind == "root" {
		return fmt.Errorf("role %q: root ARN is not allowed in admin_roles", p)
	}
	if strings.Contains(r.name, "*") {
		return fmt.Errorf("role %q: wildcard is not allowed in admin_roles", p)
	}
	return nil
}

// AdminRoleFromCaller normalizes an STS GetCallerIdentity ARN for a report's admin_roles:
// assumed-role ARNs become the IAM role ARN without session name, IAM user ARNs are kept as-is,
// and root or invalid ARNs are skipped.
func AdminRoleFromCaller(callerARN string) (string, bool) {
	c, err := ParseCaller(callerARN)
	if err != nil || c.Kind == "root" {
		return "", false
	}
	if CheckAdminRole(c.ARN) != nil {
		return "", false
	}
	return c.ARN, true
}

// MergeAdminRoles merges callerARN into prev: newest first, deduplicated, invalid entries dropped,
// capped at MaxAdminRoles.
func MergeAdminRoles(prev []string, callerARN string) []string {
	out := make([]string, 0, MaxAdminRoles)
	seen := make(map[string]bool, MaxAdminRoles)
	add := func(arn string) {
		if len(out) >= MaxAdminRoles || seen[arn] || CheckAdminRole(arn) != nil {
			return
		}
		seen[arn] = true
		out = append(out, arn)
	}
	if arn, ok := AdminRoleFromCaller(callerARN); ok {
		add(arn)
	}
	for _, p := range prev {
		add(p)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// MatchAdminRole returns the first entry in roles that matches c within reportAccount, or "".
// It never matches across accounts, never matches root, and rejects wildcard or invalid entries.
func MatchAdminRole(roles []string, reportAccount string, c Caller) string {
	if reportAccount == "" || c.Account != reportAccount || c.Kind == "root" {
		return ""
	}
	for _, p := range roles {
		if CheckAdminRole(p) != nil || RoleAccount(p) != reportAccount {
			continue
		}
		if MatchRole(p, c) {
			return p
		}
	}
	return ""
}

// MaxAppliedBy is the maximum number of recent apply callers kept in a report's applied_by.
const MaxAppliedBy = 5

// Applier is one recent caller of bedrock-admin apply, move or uninstall recorded in a report's
// applied_by. Informational only: session names are caller-chosen for plain AssumeRole and are
// never used for access control.
type Applier struct {
	Identity  string    `json:"identity"`
	ARN       string    `json:"arn"`
	AppliedAt time.Time `json:"applied_at"`
	Version   string    `json:"version,omitempty"`
}

// ApplierFromCaller builds an Applier from an STS GetCallerIdentity ARN: the STS session name for
// an assumed role, or the IAM user name for an IAM user. Root and invalid ARNs are skipped.
func ApplierFromCaller(callerARN string, appliedAt time.Time, version string) (Applier, bool) {
	c, err := ParseCaller(callerARN)
	if err != nil || c.Kind == "root" || CheckAdminRole(c.ARN) != nil {
		return Applier{}, false
	}
	id := c.Session
	if c.Kind == "user" {
		id = c.Name
	}
	if id == "" {
		return Applier{}, false
	}
	return Applier{
		Identity:  id,
		ARN:       c.ARN,
		AppliedAt: appliedAt.UTC().Truncate(time.Second),
		Version:   version,
	}, true
}

// MergeAppliedBy merges callerARN into prev: newest first, deduplicated by identity, invalid
// entries dropped, capped at MaxAppliedBy.
func MergeAppliedBy(prev []Applier, callerARN string, appliedAt time.Time, version string) []Applier {
	out := make([]Applier, 0, MaxAppliedBy)
	seen := make(map[string]bool, MaxAppliedBy)
	add := func(a Applier) {
		if len(out) >= MaxAppliedBy || a.Identity == "" || seen[a.Identity] || CheckAdminRole(a.ARN) != nil {
			return
		}
		seen[a.Identity] = true
		out = append(out, a)
	}
	if cur, ok := ApplierFromCaller(callerARN, appliedAt, version); ok {
		add(cur)
	}
	for _, p := range prev {
		add(p)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
