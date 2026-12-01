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
global_roles: ["arn:aws:iam::111122223333:role/AWSReservedSSO_FleetAdmin_*"]
`), 0o600)
	secret := filepath.Join(dir, "secret")
	_ = os.WriteFile(secret, []byte(strings.Repeat("x", 40)+"\n"), 0o600)
	c, err := Load(env(map[string]string{
		"BEDROCK_FLEET_CONFIG": file, "BEDROCK_FLEET_SESSION_SECRET_FILE": secret,
		"BEDROCK_FLEET_BUCKET": "other", "BEDROCK_FLEET_DISCOVER_QUEUE": "false", "BEDROCK_FLEET_STS_REGIONS": "us-west-2,eu-west-1",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Bucket != "other" || c.PullInterval != 10*time.Minute || c.ResyncInterval != time.Hour || *c.DiscoverQueue ||
		c.SessionSecret != strings.Repeat("x", 40) || len(c.STSRegions) != 2 || c.Listen != ":8080" || c.GlobalRoles[0] != "arn:aws:iam::111122223333:role/AWSReservedSSO_FleetAdmin_*" || c.SessionTTL != 8*time.Hour {
		t.Errorf("got %+v", c)
	}
}

func TestCheck(t *testing.T) {
	_, err := Load(env(nil))
	for _, want := range []string{"BUCKET", "DATABASE_URL", "BASE_URL", "SESSION_SECRET", "GLOBAL_ROLES"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("missing %s: %v", want, err)
		}
	}
	base := map[string]string{"BEDROCK_FLEET_BUCKET": "b", "BEDROCK_FLEET_DATABASE_URL": "sqlite:x.db", "BEDROCK_FLEET_BASE_URL": "http://localhost:8080",
		"BEDROCK_FLEET_SESSION_SECRET": strings.Repeat("x", 32), "BEDROCK_FLEET_DEV_ROLE": "arn:aws:iam::111122223333:role/fleet-admin"}
	if _, err := Load(env(base)); err == nil || !strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("dev sign-in on every interface: %v", err)
	}
	base["BEDROCK_FLEET_LISTEN"] = "127.0.0.1:8080"
	if _, err := Load(env(base)); err != nil {
		t.Errorf("dev: %v", err)
	}
	base["BEDROCK_FLEET_GLOBAL_ROLES"] = "arn:aws:iam::111122223333:role/a*/b,arn:aws:iam::1:role/x"
	base["BEDROCK_FLEET_STS_REGIONS"] = "us-west-2,https://evil"
	base["BEDROCK_FLEET_SESSION_TTL"] = "1m"
	if _, err := Load(env(base)); err == nil || strings.Count(err.Error(), "GLOBAL_ROLES") != 2 || !strings.Contains(err.Error(), "STS_REGIONS") ||
		!strings.Contains(err.Error(), "SESSION_TTL") {
		t.Errorf("bad roles, regions and TTL: %v", err)
	}
	delete(base, "BEDROCK_FLEET_GLOBAL_ROLES")
	delete(base, "BEDROCK_FLEET_STS_REGIONS")
	delete(base, "BEDROCK_FLEET_SESSION_TTL")
	base["BEDROCK_FLEET_PULL_INTERVAL"] = "1s"
	base["BEDROCK_FLEET_QUEUE_URL"] = "http://x"
	if _, err := Load(env(base)); err == nil || !strings.Contains(err.Error(), "PULL_INTERVAL") || !strings.Contains(err.Error(), "QUEUE_URL") {
		t.Errorf("bad values: %v", err)
	}
	for k := range map[string]bool{"BEDROCK_FLEET_PULL_INTERVAL": true, "BEDROCK_FLEET_QUEUE_URL": true} {
		delete(base, k)
	}
	c, err := Load(env(base))
	if err != nil || c.AuditRetention != 365*24*time.Hour || len(c.Proxies) != 0 {
		t.Errorf("defaults: retention %v, proxies %v, %v", c.AuditRetention, c.Proxies, err)
	}
	base["BEDROCK_FLEET_AUDIT_RETENTION"] = "12h"
	if _, err := Load(env(base)); err == nil || !strings.Contains(err.Error(), "AUDIT_RETENTION: at least 1d") {
		t.Errorf("retention under a day: %v", err)
	}
	base["BEDROCK_FLEET_TRUSTED_PROXIES"] = "10.0.0.0/16,nonsense"
	if _, err := Load(env(base)); err == nil || !strings.Contains(err.Error(), "nonsense") {
		t.Errorf("bad proxy: %v", err)
	}
	base["BEDROCK_FLEET_AUDIT_RETENTION"] = "0"
	base["BEDROCK_FLEET_TRUSTED_PROXIES"] = "10.0.0.0/16, 192.0.2.10"
	if c, err := Load(env(base)); err != nil || c.AuditRetention != 0 || len(c.Proxies) != 2 || c.Proxies[1].Bits() != 32 {
		t.Errorf("keep forever and two proxies: %+v, %v", c, err)
	}
}

func TestParseRetention(t *testing.T) {
	for _, c := range []struct {
		in   string
		want time.Duration
	}{{"0", 0}, {"30d", 30 * 24 * time.Hour}, {"36h", 36 * time.Hour}, {" 7d ", 7 * 24 * time.Hour}} {
		if got, err := ParseRetention(c.in); err != nil || got != c.want {
			t.Errorf("%q = %v, %v; want %v", c.in, got, err, c.want)
		}
	}
	for _, in := range []string{"", "-1d", "d", "1y", "-5h"} {
		if _, err := ParseRetention(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestAccountNames(t *testing.T) {
	m, err := ParseAccountNames("# names\n111122223333=Production, 444455556666 = Dev team\n\n")
	if err != nil || len(m) != 2 || m["111122223333"] != "Production" || m["444455556666"] != "Dev team" {
		t.Errorf("got %v, %v", m, err)
	}
	for _, bad := range []string{"1111=x", "111122223333", "111122223333="} {
		if _, err := ParseAccountNames(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "names")
	_ = os.WriteFile(file, []byte("111122223333=Production\n"), 0o600)
	base := map[string]string{"BEDROCK_FLEET_BUCKET": "b", "BEDROCK_FLEET_DATABASE_URL": "sqlite:x.db", "BEDROCK_FLEET_BASE_URL": "http://localhost:8080",
		"BEDROCK_FLEET_SESSION_SECRET": strings.Repeat("x", 32), "BEDROCK_FLEET_DEV_ROLE": "arn:aws:iam::111122223333:role/a", "BEDROCK_FLEET_LISTEN": "127.0.0.1:8080",
		"BEDROCK_FLEET_ACCOUNT_NAMES_FILE": file}
	if c, err := Load(env(base)); err != nil || c.AccountNames["111122223333"] != "Production" {
		t.Errorf("file: %v %v", c.AccountNames, err)
	}
	base["BEDROCK_FLEET_ACCOUNT_NAMES_FILE"], base["BEDROCK_FLEET_ACCOUNT_NAMES"] = "", "12=x"
	if _, err := Load(env(base)); err == nil || !strings.Contains(err.Error(), "ACCOUNT_NAMES") {
		t.Errorf("bad env: %v", err)
	}
}

func TestDatabaseIAMAuth(t *testing.T) {
	base := map[string]string{"BEDROCK_FLEET_BUCKET": "b", "BEDROCK_FLEET_BASE_URL": "http://localhost:8080",
		"BEDROCK_FLEET_SESSION_SECRET": strings.Repeat("x", 32), "BEDROCK_FLEET_DEV_ROLE": "arn:aws:iam::111122223333:role/a", "BEDROCK_FLEET_LISTEN": "127.0.0.1:8080",
		"BEDROCK_FLEET_DATABASE_IAM_AUTH": "true"}
	for url, want := range map[string]string{
		"postgres://fleet_app@db.example.com:5432/fleet?sslmode=verify-full": "",
		"sqlite:x.db": "postgres://",
		"postgres://fleet_app:pw@db.example.com/fleet?sslmode=require": "password",
		"postgres://db.example.com/fleet?sslmode=require":              "user",
		"postgres://fleet_app@db.example.com/fleet":                    "sslmode",
	} {
		base["BEDROCK_FLEET_DATABASE_URL"] = url
		_, err := Load(env(base))
		if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", url, err, want)
		}
	}
	base["BEDROCK_FLEET_DATABASE_URL"] = "postgres://fleet_app@db.example.com/fleet?sslmode=require"
	base["BEDROCK_FLEET_DATABASE_PASSWORD"] = "pw"
	if _, err := Load(env(base)); err == nil {
		t.Error("IAM auth with a password: no error")
	}
}
