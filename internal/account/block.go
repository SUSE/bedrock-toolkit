package account

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"

	"github.com/SUSE/bedrock-toolkit/internal/config"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// BlockPolicyFile is what bedrock-admin block policy writes for the org admin.
const BlockPolicyFile = "bedrock-block-policy.json"

// SSORole is one AWSReservedSSO_* role: a permission set assigned to this account.
type SSORole struct {
	PermissionSet string
	Inline        string // AwsSSOInlinePolicy, "" if none
	Managed       []string
}

// PermissionSetName extracts the permission set from AWSReservedSSO_<name>_<hash>.
func PermissionSetName(role string) string {
	n := strings.TrimPrefix(role, "AWSReservedSSO_")
	if i := strings.LastIndex(n, "_"); i > 0 {
		return n[:i]
	}
	return n
}

// CallerPermissionSet extracts the permission set name from an SSO caller ARN, or "" if not SSO.
func CallerPermissionSet(callerArn string) string {
	for _, seg := range strings.Split(callerArn, "/") {
		if strings.HasPrefix(seg, "AWSReservedSSO_") {
			return PermissionSetName(seg)
		}
	}
	return ""
}

// AllowsAssume reports whether an SSO role may assume personal Bedrock roles.
func AllowsAssume(r SSORole) bool {
	return policy.AllowsAssumePersonalRole(r.Inline) || broadManaged(r.Managed)
}

// BlockCheck is the result of checking every permission set.
type BlockCheck struct {
	Checked       []string
	MissingBlock  []string
	MissingAssume []string
}

// CheckSSORoles finds the permission sets (other than the admin ones) missing the bedrock-admin
// block deny for account or sts:AssumeRole on the personal roles.
func CheckSSORoles(roles []SSORole, adminPermissionSets []string, account string) BlockCheck {
	var c BlockCheck
	for _, r := range roles {
		if slices.Contains(adminPermissionSets, r.PermissionSet) {
			continue
		}
		c.Checked = append(c.Checked, r.PermissionSet)
		if !policy.HasBlockFor(r.Inline, account) {
			c.MissingBlock = append(c.MissingBlock, r.PermissionSet)
		}
		if !AllowsAssume(r) {
			c.MissingAssume = append(c.MissingAssume, r.PermissionSet)
		}
	}
	sort.Strings(c.Checked)
	sort.Strings(c.MissingBlock)
	sort.Strings(c.MissingAssume)
	return c
}

func broadManaged(names []string) bool {
	for _, n := range names {
		if n == "AdministratorAccess" || n == "PowerUserAccess" {
			return true
		}
	}
	return false
}

// SSORoleNames lists the permission set names for every AWSReservedSSO_* role in the account.
func SSORoleNames(ctx context.Context, c *iam.Client) ([]string, error) {
	var out []string
	p := iam.NewListRolesPaginator(c, &iam.ListRolesInput{PathPrefix: aws.String(policy.SSORolePathPrefix)})
	for p.HasMorePages() {
		r, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, role := range r.Roles {
			name := aws.ToString(role.RoleName)
			if !strings.HasPrefix(name, "AWSReservedSSO_") {
				continue
			}
			ps := PermissionSetName(name)
			if !slices.Contains(out, ps) {
				out = append(out, ps)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// SSORoles reads every permission set role in the account.
func SSORoles(ctx context.Context, c *iam.Client) ([]SSORole, error) {
	var out []SSORole
	p := iam.NewListRolesPaginator(c, &iam.ListRolesInput{PathPrefix: aws.String(policy.SSORolePathPrefix)})
	for p.HasMorePages() {
		r, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, role := range r.Roles {
			name := aws.ToString(role.RoleName)
			if !strings.HasPrefix(name, "AWSReservedSSO_") {
				continue
			}
			s := SSORole{PermissionSet: PermissionSetName(name)}
			pol, err := c.GetRolePolicy(ctx, &iam.GetRolePolicyInput{RoleName: aws.String(name), PolicyName: aws.String(policy.SSOInlinePolicyName)})
			switch {
			case err == nil:
				s.Inline = policy.Decode(aws.ToString(pol.PolicyDocument))
			case !isNoSuchEntity(err):
				return nil, err
			}
			ap, err := c.ListAttachedRolePolicies(ctx, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String(name)})
			if err != nil {
				return nil, err
			}
			for _, a := range ap.AttachedPolicies {
				s.Managed = append(s.Managed, aws.ToString(a.PolicyName))
			}
			out = append(out, s)
		}
	}
	return out, nil
}

// AdminPermissionSets returns the permission sets an existing deny exempts, or the defaults.
func AdminPermissionSets(roles []SSORole) []string {
	var out []string
	for _, r := range roles {
		for _, ps := range policy.ExemptPermissionSets(r.Inline) {
			if !slices.Contains(out, ps) {
				out = append(out, ps)
			}
		}
	}
	if len(out) > 0 {
		return out
	}
	return config.DefaultAdminPermissionSets()
}

// CheckBlockPolicyLockout checks whether exempting adminSets in an account with ssoSets would lock
// out every admin (error) or lock out the caller's own SSO permission set (warning).
func CheckBlockPolicyLockout(ssoSets, adminSets []string, callerArn string) (warn string, err error) {
	var present []string
	for _, ps := range adminSets {
		if slices.Contains(ssoSets, ps) {
			present = append(present, ps)
		}
	}
	callerPS := CallerPermissionSet(callerArn)
	if len(present) == 0 {
		who := ""
		if callerPS != "" {
			who = fmt.Sprintf(" (you are signed in as %s)", callerPS)
		}
		return "", fmt.Errorf("none of the exempt permission sets (%s) have an SSO role in this account%s; "+
			"pass an assigned admin permission set with --admin-permission-set (see admin-guide.md#admin-permissions)",
			strings.Join(adminSets, ", "), who)
	}
	if callerPS != "" && !slices.Contains(adminSets, callerPS) {
		return fmt.Sprintf("you are signed in as %s, which is not exempt; after the block, run bedrock-admin as %s",
			callerPS, strings.Join(present, " or ")), nil
	}
	return "", nil
}

// Instructions is the text for the org admin who applies the deny.
func Instructions(path, account string, adminSets []string) string {
	flags := make([]string, len(adminSets))
	for i, ps := range adminSets {
		flags[i] = "--admin-permission-set " + ps
	}
	flagStr := strings.Join(flags, " ")
	listStr := strings.Join(adminSets, ", ")
	return fmt.Sprintf(`
Wrote %[1]s. Blocking model calls outside personal roles needs AWS Organizations rights.
Send the file to your Organizations admin with these instructions:

  Block Bedrock model calls outside personal roles in account %[2]s, either way:
  - SCP (preferred; covers every permission set, including future ones; has no effect if %[2]s
    is the management account):
      bedrock-admin block apply --account %[2]s --method scp %[3]s
    or create an SCP from the file and attach it to the account.
  - Permission sets:
      bedrock-admin block apply --account %[2]s --method permission-set %[3]s
    or add the statement in the file to the inline policy of every permission set assigned to
    the account except %[4]s, then re-provision them.

Check the result with: bedrock-admin block status
`, path, account, flagStr, listStr)
}
