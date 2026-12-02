package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// GroupsPrefix is where the central bucket keeps its groups, one file per group. Only the bucket's
// account writes there: setups write under their account ID only.
const GroupsPrefix = "_groups/"

// AccessPointPrefix starts the name of every group's access point: bedrock-<group>.
const AccessPointPrefix = "bedrock-"

// Group is a group of setups whose admins (readers) may read their reports, through the group's
// access point, without access to the setups' accounts. The file in the bucket is the single
// source of truth: fleet init and fleet group add make the access point match it.
type Group struct {
	Schema int    `json:"schema"`
	Name   string `json:"name"`
	// Members are account IDs (every setup of the account) or account/id (one setup).
	Members []string `json:"members"`
	// Readers are the IAM principal ARNs that may read the group: with the CLI through the access
	// point, and in the web app when they sign in with AWS.
	Readers     []string  `json:"readers,omitempty"`
	AccessPoint string    `json:"access_point"`
	UpdatedAt   time.Time `json:"updated_at"`
}

var (
	groupNameRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,38}[a-z0-9])?$`)
	readerRe    = regexp.MustCompile(`^arn:aws(?:-[a-z]+)*:iam::\d{12}:(?:root|(?:role|user)/[\w+=,.@/-]{1,512})$`)
)

// CheckGroupName checks a group name: 1-40 lowercase letters, digits and single hyphens, as it
// becomes the access point bedrock-<name>.
func CheckGroupName(name string) error {
	if !groupNameRe.MatchString(name) || strings.Contains(name, "--") || strings.HasSuffix(name, "-s3alias") {
		return fmt.Errorf("group name %q: use 1-40 lowercase letters, digits and single hyphens, starting and ending with a letter or digit", name)
	}
	return nil
}

// ParseMember splits a member into its account and canonical setup id (empty for a whole account).
// Setup ids with '-' or '_' separators are accepted and canonicalized.
func ParseMember(m string) (account, id string, err error) {
	acc, rawID, hasSlash := strings.Cut(m, "/")
	if !accountRe.MatchString(acc) {
		return "", "", fmt.Errorf("member %q: use a 12-digit account ID, or account/id for one setup", m)
	}
	if !hasSlash {
		return acc, "", nil
	}
	if !config.ValidID(rawID) {
		return "", "", fmt.Errorf("member %q: use a 12-digit account ID, or account/id for one setup", m)
	}
	return acc, config.CanonicalID(rawID), nil
}

// CheckReader checks a reader: an IAM role, user or account root ARN, without wildcards.
func CheckReader(arn string) error {
	if !readerRe.MatchString(arn) || strings.ContainsAny(arn, "*?") {
		return fmt.Errorf("reader %q: use an IAM role, user or account root ARN (arn:aws:iam::<account>:role/<name>)", arn)
	}
	return nil
}

// Check validates the group.
func (g Group) Check() error {
	if err := CheckGroupName(g.Name); err != nil {
		return err
	}
	for _, m := range g.Members {
		if _, _, err := ParseMember(m); err != nil {
			return err
		}
	}
	for _, r := range g.Readers {
		if err := CheckReader(r); err != nil {
			return err
		}
	}
	return nil
}

// GroupKey is the object key of a group.
func GroupKey(name string) string { return GroupsPrefix + name + ".json" }

// AccessPointName is the name of a group's access point.
func AccessPointName(group string) string { return AccessPointPrefix + group }

// GroupFromAccessPoint is the group of an access point ARN, its region and account.
func GroupFromAccessPoint(arn string) (group, region, account string, err error) {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) != 6 || !strings.HasPrefix(parts[0]+":"+parts[1], "arn:aws") || parts[2] != "s3" ||
		!strings.HasPrefix(parts[5], "accesspoint/"+AccessPointPrefix) {
		return "", "", "", fmt.Errorf("%q isn't a fleet group's access point ARN (arn:aws:s3:<region>:<account>:accesspoint/bedrock-<group>)", arn)
	}
	group = strings.TrimPrefix(parts[5], "accesspoint/"+AccessPointPrefix)
	if err := CheckGroupName(group); err != nil {
		return "", "", "", err
	}
	return group, parts[3], parts[4], nil
}

// Normalize canonicalizes member setup ids, sorts and dedupes the lists, and drops setup members
// whose whole account is a member.
func (g *Group) Normalize() {
	canon := make([]string, len(g.Members))
	for i, m := range g.Members {
		if acc, id, err := ParseMember(m); err == nil {
			if id == "" {
				canon[i] = acc
			} else {
				canon[i] = acc + "/" + id
			}
		} else {
			canon[i] = m
		}
	}
	g.Members = sortedUnique(canon)
	accounts := map[string]bool{}
	for _, m := range g.Members {
		if acc, id, err := ParseMember(m); err == nil && id == "" {
			accounts[acc] = true
		}
	}
	g.Members = slices.DeleteFunc(g.Members, func(m string) bool {
		acc, id, err := ParseMember(m)
		return err == nil && id != "" && accounts[acc]
	})
	g.Readers = sortedUnique(g.Readers)
}

func sortedUnique(s []string) []string {
	out := slices.Clone(s)
	sort.Strings(out)
	return slices.Compact(out)
}

// Contains reports whether the report's setup is a member of the group.
func (g Group) Contains(account, id string) bool {
	want := config.CanonicalID(id)
	for _, m := range g.Members {
		acc, mid, err := ParseMember(m)
		if err == nil && acc == account && (mid == "" || mid == want) {
			return true
		}
	}
	return false
}

// Keep returns the reports of the group's members.
func (g Group) Keep(reports []Report) []Report {
	var out []Report
	for _, r := range reports {
		if g.Contains(r.Account, r.ID) {
			out = append(out, r)
		}
	}
	return out
}

// ObjectPatterns are the keys (with * wildcards) a reader of the group may get: its members'
// reports and usage files, and the group's own file.
func (g Group) ObjectPatterns() []string {
	var out []string
	for _, m := range g.Members {
		acc, id, err := ParseMember(m)
		switch {
		case err != nil:
		case id == "":
			out = append(out, acc+"/*")
		default:
			out = append(out, Key(acc, id), acc+"/"+id+"/usage/*")
		}
	}
	return append(out, GroupKey(g.Name))
}

// ListPrefixes are the s3:prefix patterns a reader of the group may list. Listing a setup's own
// keys lets S3 answer "not found" rather than "access denied" for a missing usage file.
func (g Group) ListPrefixes() []string {
	var out []string
	for _, m := range g.Members {
		acc, id, err := ParseMember(m)
		switch {
		case err != nil:
		case id == "":
			out = append(out, acc+"/*")
		default:
			out = append(out, Key(acc, id), acc+"/"+id+"/*")
		}
	}
	return out
}

// Scope is what a reader of the group reads.
func (g Group) Scope() Scope {
	var sc Scope
	for _, m := range g.Members {
		acc, id, err := ParseMember(m)
		switch {
		case err != nil:
		case id == "":
			sc.Prefixes = append(sc.Prefixes, acc+"/")
		default:
			sc.Keys = append(sc.Keys, Key(acc, id))
		}
	}
	return sc
}

// AccessPointPolicy is the policy of the group's access point.
func (g Group) AccessPointPolicy() string {
	return policy.GroupAccessPointPolicy(g.AccessPoint, g.Readers, g.ObjectPatterns(), g.ListPrefixes())
}

// PutGroup writes the group to the bucket.
func PutGroup(ctx context.Context, p Putter, bucket string, g Group) error {
	b, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		return err
	}
	if _, err := p.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(GroupKey(g.Name)),
		Body: bytes.NewReader(b), ContentType: aws.String("application/json")}); err != nil {
		return fmt.Errorf("writing s3://%s/%s: %w", bucket, GroupKey(g.Name), err)
	}
	return nil
}

// ReadGroup reads one group from the bucket, or an access point that may read it.
func ReadGroup(ctx context.Context, r Reader, bucket, name string) (Group, error) {
	var g Group
	o, err := r.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(GroupKey(name))})
	if err != nil {
		return g, err
	}
	defer func() { _ = o.Body.Close() }()
	if err := json.NewDecoder(o.Body).Decode(&g); err != nil {
		return g, fmt.Errorf("%s: not a group: %w", GroupKey(name), err)
	}
	if g.Name != name {
		return g, fmt.Errorf("%s: says it is group %q", GroupKey(name), g.Name)
	}
	return g, nil
}

// ListGroupNames lists the names of the groups in the bucket.
func ListGroupNames(ctx context.Context, r Reader, bucket string) ([]string, error) {
	var names []string
	var token *string
	for {
		l, err := r.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(GroupsPrefix), ContinuationToken: token})
		if err != nil {
			return nil, fmt.Errorf("listing s3://%s/%s: %w", bucket, GroupsPrefix, err)
		}
		for _, o := range l.Contents {
			k := aws.ToString(o.Key)
			if n, ok := strings.CutSuffix(strings.TrimPrefix(k, GroupsPrefix), ".json"); ok && !strings.Contains(n, "/") {
				names = append(names, n)
			}
		}
		if !aws.ToBool(l.IsTruncated) {
			sort.Strings(names)
			return names, nil
		}
		token = l.NextContinuationToken
	}
}

// ReadGroups reads every group in the bucket, sorted by name, in parallel (bounded). Files that
// aren't valid groups are returned as problems.
func ReadGroups(ctx context.Context, r Reader, bucket string) ([]Group, []string, error) {
	names, err := ListGroupNames(ctx, r, bucket)
	if err != nil {
		return nil, nil, err
	}
	groups := make([]*Group, len(names))
	errs := make([]error, len(names))
	forEach(len(names), func(i int) {
		g, err := ReadGroup(ctx, r, bucket, names[i])
		if err == nil {
			err = g.Check()
		}
		if err != nil {
			errs[i] = err
			return
		}
		groups[i] = &g
	})
	var out []Group
	var problems []string
	for i, g := range groups {
		if g != nil {
			out = append(out, *g)
		} else {
			problems = append(problems, fmt.Sprintf("%s: %v", GroupKey(names[i]), errs[i]))
		}
	}
	return out, problems, nil
}

// readConcurrency bounds the parallel reads of the bucket.
const readConcurrency = 8

// forEach runs f(0..n-1) with at most readConcurrency at once.
func forEach(n int, f func(i int)) {
	sem := make(chan struct{}, readConcurrency)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			f(i)
		}()
	}
	wg.Wait()
}
