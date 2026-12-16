package cliapp

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SUSE/bedrock-toolkit/internal/config"
)

func clearAmbientEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"AWS_PROFILE",
		"AWS_ACCESS_KEY_ID",
		"AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI",
	} {
		t.Setenv(k, "")
	}
}

func writeAWSFiles(t *testing.T, cfgText, credsText string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config")
	credsPath := filepath.Join(dir, "credentials")
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credsPath, []byte(credsText), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", cfgPath)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credsPath)
}

func TestResolveProfileInteractiveAndCaching(t *testing.T) {
	clearAmbientEnv(t)
	writeAWSFiles(t, `
[profile bedrock]
role_arn = arn:aws:iam::111122223333:role/bedrock-users/acme/bedrock-user-acme-achen
source_profile = admin
region = us-west-2

[profile admin]
sso_start_url = https://example.awsapps.com/start
sso_region = us-east-1
sso_account_id = 111122223333
region = us-east-1
`, `[keys]
aws_access_key_id = AKIAEXAMPLE
aws_secret_access_key = secret
`)

	var errBuf bytes.Buffer
	b := New("test")
	b.In = strings.NewReader("2\n")
	b.Err = &errBuf
	b.Terminal = func() bool { return true }

	// First call prompts: non-personal profiles (admin, keys) come before personal bedrock role.
	got, err := b.ResolveProfile(nil)
	if err != nil || got != "keys" {
		t.Fatalf("first ResolveProfile = %q, %v\n%s", got, err, errBuf.String())
	}
	promptOut := errBuf.String()
	if !strings.Contains(promptOut, "1) admin (SSO, account 111122223333, us-east-1)") ||
		!strings.Contains(promptOut, "2) keys (access key)") ||
		!strings.Contains(promptOut, "3) bedrock (role, account 111122223333, us-west-2, personal Bedrock role)") {
		t.Errorf("unexpected prompt listing:\n%s", promptOut)
	}

	// Second call reuses cached profile without prompting again.
	errBuf.Reset()
	got2, err := b.ResolveProfile(nil)
	if err != nil || got2 != "keys" || errBuf.Len() != 0 {
		t.Fatalf("second ResolveProfile = %q, %v, prompt %q", got2, err, errBuf.String())
	}
	if p := b.ProfileFor(nil); p != "keys" {
		t.Fatalf("ProfileFor = %q, want keys", p)
	}
}

func TestResolveProfileNonInteractiveFlags(t *testing.T) {
	clearAmbientEnv(t)
	writeAWSFiles(t, "[profile admin]\nregion = us-east-1\n", "[keys]\naws_access_key_id = AKIAEXAMPLE\n")

	for _, tc := range []struct {
		name     string
		terminal bool
		json     bool
		yes      bool
	}{
		{"non-TTY", false, false, false},
		{"--json", true, true, false},
		{"--yes", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var errBuf bytes.Buffer
			b := New("test")
			b.In = strings.NewReader("1\n")
			b.Err = &errBuf
			b.Terminal = func() bool { return tc.terminal }
			b.JSON = tc.json
			b.Yes = tc.yes

			got, err := b.ResolveProfile(nil)
			if err == nil || got != "" {
				t.Fatalf("expected error, got %q, %v", got, err)
			}
			if !strings.Contains(err.Error(), "admin, keys") {
				t.Errorf("error should list configured profiles: %v", err)
			}
			if errBuf.Len() != 0 {
				t.Errorf("should not write prompt in %s mode: %q", tc.name, errBuf.String())
			}
		})
	}
}

func TestResolveProfilePreservesImplicitDefaults(t *testing.T) {
	t.Run("flag --profile", func(t *testing.T) {
		clearAmbientEnv(t)
		writeAWSFiles(t, "[profile admin]\nregion = us-east-1\n", "")
		b := New("test")
		b.Profile = "explicit"
		b.Terminal = func() bool { return true }
		if got, err := b.ResolveProfile(nil); err != nil || got != "explicit" {
			t.Fatalf("got %q, %v", got, err)
		}
	})

	t.Run("AWS_PROFILE", func(t *testing.T) {
		clearAmbientEnv(t)
		t.Setenv("AWS_PROFILE", "from-env")
		writeAWSFiles(t, "[profile admin]\nregion = us-east-1\n", "")
		b := New("test")
		b.Terminal = func() bool { return true }
		if got, err := b.ResolveProfile(nil); err != nil || got != "" {
			t.Fatalf("got %q, %v", got, err)
		}
	})

	t.Run("bedrock.yaml profile", func(t *testing.T) {
		clearAmbientEnv(t)
		writeAWSFiles(t, "[profile admin]\nregion = us-east-1\n", "")
		b := New("test")
		b.Terminal = func() bool { return true }
		if got, err := b.ResolveProfile(&config.Config{Profile: "from-yaml"}); err != nil || got != "from-yaml" {
			t.Fatalf("got %q, %v", got, err)
		}
	})

	t.Run("default profile", func(t *testing.T) {
		clearAmbientEnv(t)
		writeAWSFiles(t, "[default]\nregion = us-east-1\n\n[profile admin]\nregion = us-west-2\n", "")
		b := New("test")
		b.Terminal = func() bool { return true }
		if got, err := b.ResolveProfile(nil); err != nil || got != "" {
			t.Fatalf("got %q, %v", got, err)
		}
	})

	t.Run("ambient credentials", func(t *testing.T) {
		clearAmbientEnv(t)
		t.Setenv("AWS_ACCESS_KEY_ID", "AKIAEXAMPLE")
		writeAWSFiles(t, "[profile admin]\nregion = us-east-1\n", "")
		b := New("test")
		b.Terminal = func() bool { return true }
		if got, err := b.ResolveProfile(nil); err != nil || got != "" {
			t.Fatalf("got %q, %v", got, err)
		}
	})
}
