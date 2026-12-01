package fleet

import "testing"

func TestVersionBefore(t *testing.T) {
	for _, c := range []struct {
		v, min string
		want   bool
	}{{"1.1.9", "1.2.0", true}, {"1.2.0", "1.2.0", false}, {"v1.10.0", "1.2.0", false}, {"0.9.0", "1.1.0", true}, {"dev", "1.2.0", false}, {"1.6.0-99-gabc", "1.2.0", false}} {
		if got := VersionBefore(c.v, c.min); got != c.want {
			t.Errorf("VersionBefore(%q, %q) = %v", c.v, c.min, got)
		}
	}
}
