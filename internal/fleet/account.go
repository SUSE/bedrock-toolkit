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
)

// AccountsPrefix is where the central bucket keeps its account admins, one file per account. Like
// _groups/, only the bucket's account writes there.
const AccountsPrefix = "_accounts/"

// AccountAdmin maps an account, or single setups in it, to the identity provider groups whose
// people may see those setups and their users in the web app: the account's or the setup's own
// admins. Unlike a group it has no access point; the CLI equivalent is bedrock-admin usage in the
// account itself.
type AccountAdmin struct {
	Schema  int    `json:"schema"`
	Account string `json:"account"`
	// Name is shown next to the account ID in the web app, unless the app's account_names has one.
	Name string `json:"name,omitempty"`
	// IdPGroups see every setup of the account, including later ones.
	IdPGroups []string `json:"idp_groups,omitempty"`
	// Setups are setup ID -> the IdP groups that see only that setup.
	Setups    map[string]SetupAdmins `json:"setups,omitempty"`
	UpdatedAt time.Time              `json:"updated_at"`
}

// SetupAdmins are the IdP groups of one setup's admins.
type SetupAdmins struct {
	IdPGroups []string `json:"idp_groups"`
}

// Grants returns what the IdP groups (has reports whether one is the admin's) may see in the
// account: targets in the member syntax, the account ("111122223333") when an account-wide group
// matches, else the matching setups ("111122223333/dev"), sorted.
func (a AccountAdmin) Grants(has func(string) bool) []string {
	if slices.ContainsFunc(a.IdPGroups, has) {
		return []string{a.Account}
	}
	var out []string
	for id, s := range a.Setups {
		if slices.ContainsFunc(s.IdPGroups, has) {
			out = append(out, a.Account+"/"+id)
		}
	}
	sort.Strings(out)
	return out
}

// AllIdPGroups are the account-wide and per-setup IdP groups, each once, sorted.
func (a AccountAdmin) AllIdPGroups() []string {
	out := slices.Clone(a.IdPGroups)
	for _, s := range a.Setups {
		out = append(out, s.IdPGroups...)
	}
	return sortedUnique(out)
}

// SetupIDs are the IDs with their own admins, sorted.
func (a AccountAdmin) SetupIDs() []string { return slices.Sorted(maps.Keys(a.Setups)) }

// ContainsSetup reports whether target (an account, or account/id) grants the setup account/id.
func ContainsSetup(target, account, id string) bool {
	return target == account || target == account+"/"+id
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
	if len(a.AllIdPGroups()) == 0 {
		return fmt.Errorf("account %s: no IdP groups", a.Account)
	}
	for _, id := range a.SetupIDs() {
		if _, _, err := ParseMember(a.Account + "/" + id); err != nil {
			return fmt.Errorf("account %s: setup %q: use 1-20 lowercase letters and digits", a.Account, id)
		}
		if len(a.Setups[id].IdPGroups) == 0 {
			return fmt.Errorf("account %s: setup %s has no IdP groups", a.Account, id)
		}
	}
	for _, g := range a.AllIdPGroups() {
		if err := CheckIdPGroup(g); err != nil {
			return err
		}
	}
	return nil
}

// Normalize sorts and dedupes the IdP groups and drops setups without any.
func (a *AccountAdmin) Normalize() {
	a.IdPGroups = sortedUnique(a.IdPGroups)
	for id, s := range a.Setups {
		if s.IdPGroups = sortedUnique(s.IdPGroups); len(s.IdPGroups) == 0 {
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
