package fleet

import (
	"testing"
	"time"
)

func TestEnvClock(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	if c, err := EnvClock(getenv); c != nil || err != nil {
		t.Fatalf("unset: clock %t, error %v", c != nil, err)
	}
	for in, want := range map[string]string{"2026-12-01": "2026-12-01T00:00:00Z", "2026-12-01T09:30": "2026-12-01T09:30:00Z",
		"2026-12-01T09:30:00+01:00": "2026-12-01T08:30:00Z"} {
		env[NowEnv] = in
		c, err := EnvClock(getenv)
		if err != nil {
			t.Fatal(err)
		}
		w, _ := time.Parse(time.RFC3339, want)
		if d := c().Sub(w); d < 0 || d > time.Minute {
			t.Errorf("%s: clock reads %s, want %s", in, c(), want)
		}
	}
	env[NowEnv] = "December"
	if _, err := EnvClock(getenv); err == nil {
		t.Error("a bad value is accepted")
	}
}
