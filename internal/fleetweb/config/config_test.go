package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadFileThenEnv(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "fleet.yaml")
	_ = os.WriteFile(file, []byte(`base_url: https://fleet.example.com
bucket: bedrock-reports-111122223333
database_url: postgres://fleet@db:5432/fleet
pull_interval: 10m
oidc:
  issuer: https://idp.example.com
  client_id: fleet
global_idp_groups: [fleet-admins]
`), 0o600)
	secret := filepath.Join(dir, "secret")
	_ = os.WriteFile(secret, []byte(strings.Repeat("x", 40)+"\n"), 0o600)
	c, err := Load(env(map[string]string{
		"BEDROCK_FLEET_CONFIG": file, "BEDROCK_FLEET_SESSION_SECRET_FILE": secret,
		"BEDROCK_FLEET_BUCKET": "other", "BEDROCK_FLEET_DISCOVER_QUEUE": "false", "BEDROCK_FLEET_OIDC_SCOPES": "openid,email groups",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Bucket != "other" || c.PullInterval != 10*time.Minute || c.ResyncInterval != time.Hour || *c.DiscoverQueue ||
		c.SessionSecret != strings.Repeat("x", 40) || len(c.OIDC.Scopes) != 3 || c.Listen != ":8080" || c.GlobalIdPGroups[0] != "fleet-admins" {
		t.Errorf("got %+v", c)
	}
}

func TestCheck(t *testing.T) {
	_, err := Load(env(nil))
	for _, want := range []string{"BUCKET", "DATABASE_URL", "BASE_URL", "SESSION_SECRET", "OIDC_ISSUER", "GLOBAL_IDP_GROUPS"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("missing %s: %v", want, err)
		}
	}
	base := map[string]string{"BEDROCK_FLEET_BUCKET": "b", "BEDROCK_FLEET_DATABASE_URL": "sqlite:x.db", "BEDROCK_FLEET_BASE_URL": "http://localhost:8080",
		"BEDROCK_FLEET_SESSION_SECRET": strings.Repeat("x", 32), "BEDROCK_FLEET_DEV_IDP_GROUPS": "fleet-admins"}
	if _, err := Load(env(base)); err == nil || !strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("dev sign-in on every interface: %v", err)
	}
	base["BEDROCK_FLEET_LISTEN"] = "127.0.0.1:8080"
	if _, err := Load(env(base)); err != nil {
		t.Errorf("dev: %v", err)
	}
	base["BEDROCK_FLEET_PULL_INTERVAL"] = "1s"
	base["BEDROCK_FLEET_QUEUE_URL"] = "http://x"
	if _, err := Load(env(base)); err == nil || !strings.Contains(err.Error(), "PULL_INTERVAL") || !strings.Contains(err.Error(), "QUEUE_URL") {
		t.Errorf("bad values: %v", err)
	}
}
