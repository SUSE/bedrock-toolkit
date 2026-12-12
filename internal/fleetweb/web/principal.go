package web

import (
	"regexp"
	"strings"
)

// principalDisplay is a concise human-readable IAM principal label paired with its optional full
// ARN for hover tooltip and click-to-copy. ARN is empty when the viewer should not see raw ARNs or
// when the input is not a valid IAM/STS ARN.
type principalDisplay struct {
	Label string
	ARN   string
}

var ssoRoleNameRe = regexp.MustCompile(`^AWSReservedSSO_(.+)_(?:[0-9a-fA-F]+|\*)$`)

// arnAccount extracts the AWS account ID (5th colon-separated field) from an ARN,
// or returns "" if raw is not a valid ARN or has no account ID.
func arnAccount(raw string) string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "arn:") {
		return ""
	}
	parts := strings.SplitN(s, ":", 6)
	if len(parts) < 6 || parts[1] == "" || parts[2] == "" || parts[5] == "" {
		return ""
	}
	return parts[4]
}

// formatPrincipal turns an IAM/STS principal ARN into a compact display label:
//   - IAM user:     "<name> · user · <acct>" (path stripped)
//   - SSO role:     "<PermissionSet> (SSO) · <acct>"
//   - IAM role:     "<name> · role · <acct>" (path stripped)
//   - Assumed role: "<PermissionSet> (SSO) · <acct>" or "<role> · role · <acct>"
//   - Account root: "root · <acct>"
//
// When showARN is false, the account ID and full ARN are omitted so non-global admins never see
// account IDs or raw ARNs outside their scope. Non-ARN or malformed strings are returned as-is
// with an empty ARN.
func formatPrincipal(raw string, showARN bool) principalDisplay {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "arn:") {
		return principalDisplay{Label: s}
	}
	parts := strings.SplitN(s, ":", 6)
	if len(parts) < 6 || parts[1] == "" || parts[2] == "" || parts[5] == "" {
		return principalDisplay{Label: s}
	}
	acct, res := parts[4], parts[5]
	withAcct := func(base string) string {
		if showARN && acct != "" {
			return base + " · " + acct
		}
		return base
	}
	var label string
	switch {
	case res == "root":
		label = withAcct("root")
	case strings.HasPrefix(res, "user/"):
		name := lastPathSegment(strings.TrimPrefix(res, "user/"))
		if name == "" {
			return principalDisplay{Label: s}
		}
		label = withAcct(name + " · user")
	case strings.HasPrefix(res, "role/"):
		name := lastPathSegment(strings.TrimPrefix(res, "role/"))
		if name == "" {
			return principalDisplay{Label: s}
		}
		if ps, ok := ssoPermissionSet(name); ok {
			label = withAcct(ps + " (SSO)")
		} else {
			label = withAcct(name + " · role")
		}
	case strings.HasPrefix(res, "assumed-role/"):
		rest := strings.TrimPrefix(res, "assumed-role/")
		roleName, _, _ := strings.Cut(rest, "/")
		if roleName == "" {
			return principalDisplay{Label: s}
		}
		if ps, ok := ssoPermissionSet(roleName); ok {
			label = withAcct(ps + " (SSO)")
		} else {
			label = withAcct(roleName + " · role")
		}
	default:
		return principalDisplay{Label: s}
	}
	out := principalDisplay{Label: label}
	if showARN {
		out.ARN = s
	}
	return out
}

func lastPathSegment(p string) string {
	p = strings.TrimRight(p, "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func ssoPermissionSet(roleName string) (string, bool) {
	m := ssoRoleNameRe.FindStringSubmatch(roleName)
	if m == nil {
		return "", false
	}
	return m[1], true
}
