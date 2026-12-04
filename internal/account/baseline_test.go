package account

import (
	"strings"
	"testing"
)

func TestGlobalBaselineNote(t *testing.T) {
	for v, warn := range map[string]bool{"": true, "v2.0.0": true, "v2.0.3-4-gabc": true, "v2.1.0": false, "v2.2.0": false, "dev": false} {
		env := map[string]string{}
		if v != "" {
			env[EnvVersion] = v
		}
		got := globalBaselineNote(env)
		if (got != "") != warn {
			t.Errorf("%q: %q", v, got)
		}
		if warn && (!strings.Contains(got, "bedrock claude") || !strings.Contains(got, "bedrock setup --region us-east-1 --yes") ||
			!strings.Contains(got, "list them under models:")) {
			t.Errorf("%q: the warning must say how users fix it: %q", v, got)
		}
	}
}
