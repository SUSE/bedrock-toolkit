package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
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

// AccountAdmin maps an account to the identity provider groups whose people may see its setups and
// their users in the web app: the account's own admins. Unlike a group it has no access point; the
// CLI equivalent is bedrock-admin usage in the account itself.
type AccountAdmin struct {
	Schema  int    `json:"schema"`
	Account string `json:"account"`
	// Name is shown next to the account ID in the web app, unless the app's account_names has one.
	Name      string    `json:"name,omitempty"`
	IdPGroups []string  `json:"idp_groups"`
	UpdatedAt time.Time `json:"updated_at"`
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
	if len(a.IdPGroups) == 0 {
		return fmt.Errorf("account %s: no IdP groups", a.Account)
	}
	for _, g := range a.IdPGroups {
		if err := CheckIdPGroup(g); err != nil {
			return err
		}
	}
	return nil
}

// Normalize sorts and dedupes the IdP groups.
func (a *AccountAdmin) Normalize() { a.IdPGroups = sortedUnique(a.IdPGroups) }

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
