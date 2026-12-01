package fleet

import (
	"strconv"
	"strings"
)

// Versions of bedrock-admin that added what the fleet reads.
const (
	// EmailsSince is the first version with report.include_emails, which lists each user.
	EmailsSince = "1.1.0"
	// EmailsOptInUntil is the last version where include_emails is off unless set to true; later
	// versions list users unless it's false.
	EmailsOptInUntil = "1.6.0"
	// UsageSince is the first version that sends daily usage files.
	UsageSince = "1.2.0"
)

// VersionBefore is whether bedrock-admin version v is older than min. A version that isn't
// x.y.z (such as "dev", a build from source) counts as new.
func VersionBefore(v, min string) bool {
	a, ok := parseVersion(v)
	b, okMin := parseVersion(min)
	if !ok || !okMin {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

func parseVersion(v string) ([3]int, bool) {
	var out [3]int
	v, _, _ = strings.Cut(strings.TrimPrefix(v, "v"), "-")
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// SendsUsage is whether bedrock-admin version v sends daily usage files.
func SendsUsage(v string) bool { return !VersionBefore(v, UsageSince) }
