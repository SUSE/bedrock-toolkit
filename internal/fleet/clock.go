package fleet

import (
	"fmt"
	"time"
)

// NowEnv, for tests only, sets the clock of bedrock-fleet and bedrock-fleet-web: an RFC 3339 time
// (2026-12-01T09:00:00Z) or a date (2026-12-01, midnight UTC). Time runs on from there, so a
// month's first hours can be reproduced on any day.
const NowEnv = "BEDROCK_FLEET_NOW"

// ParseNow reads a NowEnv value.
func ParseNow(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("%s: want an RFC 3339 time or a date (2026-12-01), not %q", NowEnv, s)
}

// ClockFrom is a clock that starts at at and runs from there.
func ClockFrom(at time.Time) func() time.Time {
	offset := time.Until(at)
	return func() time.Time { return time.Now().Add(offset) }
}

// EnvClock is the clock NowEnv sets, nil when it's unset.
func EnvClock(getenv func(string) string) (func() time.Time, error) {
	s := getenv(NowEnv)
	if s == "" {
		return nil, nil
	}
	at, err := ParseNow(s)
	if err != nil {
		return nil, err
	}
	return ClockFrom(at), nil
}
