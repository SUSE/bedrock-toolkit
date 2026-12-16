package awsconf

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const sample = `# my config
[default]
aws_access_key_id = AKIAEXAMPLE
region = eu-west-1

[profile sso]
sso_session = corp
sso_account_id = 111122223333
region = us-west-2

[sso-session corp]
sso_start_url = https://example.awsapps.com/start
sso_region = us-east-1

# keep me
[profile bedrock]
role_arn = old
source_profile = sso

[profile other]
s3 =
  max_concurrent_requests = 5
`

func TestParse(t *testing.T) {
	f := Parse(sample)
	if got := f.SSOProfiles(); !reflect.DeepEqual(got, []string{"sso"}) {
		t.Fatalf("sign-in profiles = %v", got)
	}
	if s := f.Profile("sso-session corp"); s != nil {
		t.Fatal("sso-session is not a profile")
	}
	if f.Profile("other").Keys["max_concurrent_requests"] != "" {
		t.Fatal("nested keys are not profile keys")
	}
	if f.String() != sample {
		t.Fatal("round trip changed the file")
	}
}

func TestSetProfileReplaces(t *testing.T) {
	f := Parse(sample)
	f.SetProfile("bedrock", []KV{{"role_arn", "new"}, {"region", "us-west-2"}})
	want := strings.Replace(sample, "[profile bedrock]\nrole_arn = old\nsource_profile = sso\n",
		"[profile bedrock]\nrole_arn = new\nregion = us-west-2\n", 1)
	if f.String() != want {
		t.Fatalf("got\n%s", f.String())
	}
	if f.Profile("bedrock").Keys["role_arn"] != "new" {
		t.Fatal("not re-parsed")
	}
}

func TestSetProfileAppends(t *testing.T) {
	f := Parse("[default]\nregion = x\n")
	f.SetProfile("bedrock", []KV{{"role_arn", "a"}})
	if got := f.String(); got != "[default]\nregion = x\n\n[profile bedrock]\nrole_arn = a\n" {
		t.Fatalf("got %q", got)
	}
	e := Parse("")
	e.SetProfile("bedrock", []KV{{"role_arn", "a"}})
	if got := e.String(); got != "[profile bedrock]\nrole_arn = a\n" {
		t.Fatalf("got %q", got)
	}
}

func TestWriteKeepsBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "aws", "config")
	f := Parse("[default]\n")
	if b, err := f.Write(path); err != nil || b != "" {
		t.Fatalf("first write: %q %v", b, err)
	}
	f.SetProfile("bedrock", []KV{{"region", "r"}})
	b, err := f.Write(path)
	if err != nil || b != path+".bak" {
		t.Fatalf("second write: %q %v", b, err)
	}
	old, _ := os.ReadFile(b)
	if string(old) != "[default]\n" {
		t.Fatalf("backup = %q", old)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", st.Mode())
	}
}

func TestProfilesAndDiscover(t *testing.T) {
	cfg := Parse(`
[sso-session corp]
sso_start_url = https://example.awsapps.com/start
sso_region = us-east-1

[profile admin]
sso_session = corp
sso_account_id = 111122223333
region = us-west-2

[profile bedrock]
role_arn = arn:aws:iam::222233334444:role/bedrock-users/acme/bedrock-user-acme-achen
source_profile = admin
region = eu-central-1

[profile keys]
region = us-east-1

[profile proc]
credential_process = /usr/local/bin/creds
`)
	creds := Parse(`
[keys]
aws_access_key_id = AKIAEXAMPLE
aws_secret_access_key = secret

[only-creds]
aws_access_key_id = AKIAEXAMPLE2
aws_secret_access_key = secret2
`)
	got := Profiles(cfg, creds)
	want := []ProfileInfo{
		{Name: "admin", Account: "111122223333", Region: "us-west-2", Kind: "SSO", SSOSession: "corp"},
		{Name: "bedrock", Account: "222233334444", Region: "eu-central-1", Kind: "role", RoleArn: "arn:aws:iam::222233334444:role/bedrock-users/acme/bedrock-user-acme-achen", Source: "admin"},
		{Name: "keys", Region: "us-east-1", Kind: "access key"},
		{Name: "only-creds", Kind: "access key"},
		{Name: "proc", Kind: "credential process"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Profiles =\n%+v\nwant\n%+v", got, want)
	}
	if s := got[0].Summary(); s != "SSO, account 111122223333, us-west-2" {
		t.Errorf("admin summary = %q", s)
	}
	if s := got[3].Summary(); s != "access key" {
		t.Errorf("only-creds summary = %q", s)
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config")
	credsPath := filepath.Join(dir, "credentials")
	if err := os.WriteFile(cfgPath, []byte(cfg.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credsPath, []byte(creds.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", cfgPath)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credsPath)
	discovered, err := Discover()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(discovered, want) {
		t.Fatalf("Discover = %+v, want %+v", discovered, want)
	}
}
