package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/SUSE/bedrock-toolkit/internal/config"
)

// AccountsPrefix is where the central bucket keeps its account admins, one file per account. Like
// _groups/, only the bucket's account writes there.
const AccountsPrefix = "_accounts/"

// AccountAdmin maps an account, or single setups in it, to the IAM roles whose callers may see
// those setups and their users in the web app: the account's or the setup's own admins. Unlike a
// group it has no access point and grants no S3 or CLI access; the CLI equivalent is
// bedrock-admin usage in the account itself.
type AccountAdmin struct {
	Schema  int    `json:"schema"`
	Account string `json:"account"`
	// Name is shown next to the account ID in the web app, unless the app's account_names has one.
	Name string `json:"name,omitempty"`
	// Roles see every setup of the account, including later ones: IAM role ARNs in the account,
	// whose name may hold * (see MatchRole).
	Roles []string `json:"roles,omitempty"`
	// Setups are setup ID -> the roles that see only that setup.
	Setups    map[string]SetupAdmins `json:"setups,omitempty"`
	UpdatedAt time.Time              `json:"updated_at"`
}

// SetupAdmins are the roles of one setup's admins.
type SetupAdmins struct {
	Roles []string `json:"roles"`
}

// Grants returns what the caller may see in the account: targets in the member syntax, the account
// ("111122223333") when an account-wide role matches, else the matching setups
// ("111122223333/dev"), sorted. Only callers of the account itself match.
func (a AccountAdmin) Grants(c Caller) []string {
	var out []string
	for _, m := range a.Matches(c) {
		out = append(out, m.Target)
	}
	return out
}

// AccountMatch is one target that an account admin mapping grants a caller, and the role mapping
// that matched.
type AccountMatch struct{ Target, Role string }

// Matches are Grants with the role mapping that matched each target.
func (a AccountAdmin) Matches(c Caller) []AccountMatch {
	if c.Account != a.Account {
		return nil
	}
	if r := MatchingRole(a.Roles, c); r != "" {
		return []AccountMatch{{a.Account, r}}
	}
	var out []AccountMatch
	for _, id := range a.SetupIDs() {
		if r := MatchingRole(a.Setups[id].Roles, c); r != "" {
			out = append(out, AccountMatch{a.Account + "/" + id, r})
		}
	}
	return out
}

// AllRoles are the account-wide and per-setup roles, each once, sorted.
func (a AccountAdmin) AllRoles() []string {
	out := slices.Clone(a.Roles)
	for _, s := range a.Setups {
		out = append(out, s.Roles...)
	}
	return sortedUnique(out)
}

// SetupIDs are the IDs with their own admins, sorted.
func (a AccountAdmin) SetupIDs() []string { return slices.Sorted(maps.Keys(a.Setups)) }

// ContainsSetup reports whether target (an account, or account/id) grants the setup account/id.
func ContainsSetup(target, account, id string) bool {
	if target == account {
		return true
	}
	acc, tid, ok := strings.Cut(target, "/")
	return ok && acc == account && config.CanonicalID(tid) == config.CanonicalID(id)
}

var accountRe = regexp.MustCompile(`^\d{12}$`)

// CheckAccount checks an account ID: 12 digits.
func CheckAccount(id string) error {
	if !accountRe.MatchString(id) {
		return fmt.Errorf("account %q: use a 12-digit account ID", id)
	}
	return nil
}

// CheckAccountName checks an account's display name: up to 64 printable characters.
func CheckAccountName(name string) error {
	if len(name) > 64 || strings.TrimSpace(name) != name || strings.IndexFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return fmt.Errorf("account name %q: up to 64 printable characters, no leading or trailing spaces", name)
	}
	return nil
}

// Check validates the account admin mapping.
func (a AccountAdmin) Check() error {
	if err := CheckAccount(a.Account); err != nil {
		return err
	}
	if err := CheckAccountName(a.Name); err != nil {
		return err
	}
	if len(a.AllRoles()) == 0 {
		return fmt.Errorf("account %s: no roles", a.Account)
	}
	for _, id := range a.SetupIDs() {
		if _, _, err := ParseMember(a.Account + "/" + id); err != nil {
			return fmt.Errorf("account %s: setup %q: use 1-20 lowercase letters and digits", a.Account, id)
		}
		if len(a.Setups[id].Roles) == 0 {
			return fmt.Errorf("account %s: setup %s has no roles", a.Account, id)
		}
	}
	for _, r := range a.AllRoles() {
		if err := CheckAccountRole(a.Account, r); err != nil {
			return err
		}
	}
	return nil
}

// CheckAccountRole checks a role of an account's admins: a valid role mapping (CheckRole) in that
// account, as an account's admins sign in with the account's own roles.
func CheckAccountRole(account, r string) error {
	if err := CheckRole(r); err != nil {
		return err
	}
	if got := RoleAccount(r); got != account {
		return fmt.Errorf("role %q is in account %s, not %s: an account's admins use the account's own roles", r, got, account)
	}
	return nil
}

// Normalize sorts and dedupes the roles and drops setups without any.
func (a *AccountAdmin) Normalize() {
	a.Roles = sortedUnique(a.Roles)
	for id, s := range a.Setups {
		if s.Roles = sortedUnique(s.Roles); len(s.Roles) == 0 {
			delete(a.Setups, id)
		} else {
			a.Setups[id] = s
		}
	}
	if len(a.Setups) == 0 {
		a.Setups = nil
	}
}

// AccountKey is the object key of an account's admins.
func AccountKey(id string) string { return AccountsPrefix + id + ".json" }

// PutAccountAdmin writes the mapping to the bucket.
func PutAccountAdmin(ctx context.Context, p Putter, bucket string, a AccountAdmin) error {
	b, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return err
	}
	if _, err := p.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(AccountKey(a.Account)),
		Body: bytes.NewReader(b), ContentType: aws.String("application/json")}); err != nil {
		return fmt.Errorf("writing s3://%s/%s: %w", bucket, AccountKey(a.Account), err)
	}
	return nil
}

// ReadAccountAdmin reads one account's mapping from the bucket.
func ReadAccountAdmin(ctx context.Context, r Reader, bucket, id string) (AccountAdmin, error) {
	var a AccountAdmin
	o, err := r.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(AccountKey(id))})
	if err != nil {
		return a, err
	}
	defer func() { _ = o.Body.Close() }()
	if err := json.NewDecoder(o.Body).Decode(&a); err != nil {
		return a, fmt.Errorf("%s: not an account admin mapping: %w", AccountKey(id), err)
	}
	if a.Account != id {
		return a, fmt.Errorf("%s: says it is account %q", AccountKey(id), a.Account)
	}
	return a, nil
}

// ReadAccountAdmins reads every account mapping in the bucket, sorted by account, in parallel
// (bounded). Files that aren't valid mappings are returned as problems.
func ReadAccountAdmins(ctx context.Context, r Reader, bucket string) ([]AccountAdmin, []string, error) {
	var ids []string
	var token *string
	for {
		l, err := r.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(AccountsPrefix), ContinuationToken: token})
		if err != nil {
			return nil, nil, fmt.Errorf("listing s3://%s/%s: %w", bucket, AccountsPrefix, err)
		}
		for _, o := range l.Contents {
			if id, ok := strings.CutSuffix(strings.TrimPrefix(aws.ToString(o.Key), AccountsPrefix), ".json"); ok && !strings.Contains(id, "/") {
				ids = append(ids, id)
			}
		}
		if !aws.ToBool(l.IsTruncated) {
			break
		}
		token = l.NextContinuationToken
	}
	sort.Strings(ids)
	got := make([]*AccountAdmin, len(ids))
	errs := make([]error, len(ids))
	forEach(len(ids), func(i int) {
		a, err := ReadAccountAdmin(ctx, r, bucket, ids[i])
		if err == nil {
			err = a.Check()
		}
		if err != nil {
			errs[i] = err
			return
		}
		got[i] = &a
	})
	var out []AccountAdmin
	var problems []string
	for i, a := range got {
		if a != nil {
			out = append(out, *a)
		} else {
			problems = append(problems, fmt.Sprintf("%s: %v", AccountKey(ids[i]), errs[i]))
		}
	}
	return out, problems, nil
}
