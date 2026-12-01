package fleet

import "testing"

func TestParseCaller(t *testing.T) {
	for arn, want := range map[string]Caller{
		"arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_Admin_0123/achen@example.com": {Partition: "aws", Account: "111122223333",
			ARN: "arn:aws:iam::111122223333:role/AWSReservedSSO_Admin_0123", Kind: "role", Name: "AWSReservedSSO_Admin_0123", Session: "achen@example.com"},
		"arn:aws:iam::111122223333:user/ops/achen": {Partition: "aws", Account: "111122223333",
			ARN: "arn:aws:iam::111122223333:user/ops/achen", Kind: "user", Name: "achen"},
		"arn:aws-us-gov:iam::111122223333:root": {Partition: "aws-us-gov", Account: "111122223333", ARN: "arn:aws-us-gov:iam::111122223333:root", Kind: "root"},
	} {
		got, err := ParseCaller(arn)
		if err != nil || got != want {
			t.Errorf("%s: %+v %v", arn, got, err)
		}
	}
	for _, arn := range []string{"", "arn:aws:sts::111122223333:federated-user/bob", "arn:aws:sts::111122223333:assumed-role/r",
		"arn:aws:iam::1111:role/r", "arn:aws:iam::111122223333:role/r", "arn:aws:sts::111122223333:assumed-role/a b/s"} {
		if _, err := ParseCaller(arn); err == nil {
			t.Errorf("%q accepted", arn)
		}
	}
	c, _ := ParseCaller("arn:aws:sts::111122223333:assumed-role/admin/achen")
	if c.Display() != "achen" {
		t.Error(c.Display())
	}
}

func TestMatchRole(t *testing.T) {
	sso, _ := ParseCaller("arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_AdministratorAccess_0123/achen@example.com")
	other, _ := ParseCaller("arn:aws:sts::444455556666:assumed-role/AWSReservedSSO_AdministratorAccess_0123/achen@example.com")
	user, _ := ParseCaller("arn:aws:iam::111122223333:user/ops/achen")
	root, _ := ParseCaller("arn:aws:iam::111122223333:root")
	for _, tc := range []struct {
		pattern string
		c       Caller
		want    bool
	}{
		{"arn:aws:iam::111122223333:role/AWSReservedSSO_AdministratorAccess_*", sso, true},
		{"arn:aws:iam::111122223333:role/aws-reserved/sso.amazonaws.com/AWSReservedSSO_AdministratorAccess_0123", sso, true},
		{"arn:aws:iam::111122223333:role/*Admin*", sso, true},
		{"arn:aws:iam::111122223333:role/*", sso, true},
		{"arn:aws:iam::111122223333:role/AWSReservedSSO_ReadOnly_*", sso, false},
		{"arn:aws:iam::111122223333:role/AWSReservedSSO_AdministratorAccess_*", other, false},
		{"arn:aws-cn:iam::111122223333:role/*", sso, false},
		{"arn:aws:iam::111122223333:role/achen", user, false},
		{"arn:aws:iam::111122223333:user/achen", user, true},
		{"arn:aws:iam::111122223333:user/ops/achen", user, true},
		{"arn:aws:iam::111122223333:user/bob", user, false},
		{"arn:aws:iam::111122223333:root", sso, false},
		{"arn:aws:iam::111122223333:root", root, true},
		{"arn:aws:iam::111122223333:role/*", root, false},
	} {
		if got := MatchRole(tc.pattern, tc.c); got != tc.want {
			t.Errorf("%s vs %s: %v", tc.pattern, tc.c.ARN, got)
		}
	}
	for _, p := range []string{"arn:aws:iam::111122223333:role/*/admin", "arn:aws:iam::111122223333:user/a*", "arn:aws:iam::*:role/a",
		"arn:aws:iam::111122223333:role/a?", "arn:aws:iam::111122223333:root/x", "admins", "arn:aws:iam::111122223333:role/"} {
		if CheckRole(p) == nil {
			t.Errorf("%q accepted", p)
		}
	}
}

func TestGlob(t *testing.T) {
	for _, tc := range []struct {
		p, s string
		want bool
	}{{"a*", "a", true}, {"*b", "ab", true}, {"a*b*c", "abc", true}, {"a*b*c", "axxbyyc", true}, {"a*a", "a", false},
		{"ab", "ab", true}, {"ab", "abc", false}, {"*x*", "y", false}} {
		if glob(tc.p, tc.s) != tc.want {
			t.Errorf("%s %s", tc.p, tc.s)
		}
	}
}

func TestPersonalSetup(t *testing.T) {
	ids := []string{"dev", "dev2", "prod"}
	for role, want := range map[string]string{"bedrock-user-dev-achen": "dev", "bedrock-user-dev2-a": "dev2", "bedrock-user-dev-": "",
		"bedrock-user-qa-a": "", "admin": ""} {
		if got := PersonalSetup(role, ids); got != want {
			t.Errorf("%s: %q", role, got)
		}
	}
}

func TestPermissionSet(t *testing.T) {
	for arn, want := range map[string]string{
		"arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_AdministratorAccess_1a2b3c4d5e6f7a8b/achen@example.com": "AdministratorAccess",
		"arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_Fleet_Read_Only_0a1b2c/achen@example.com":               "Fleet_Read_Only",
		"arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_NoHash/achen@example.com":                               "",
		"arn:aws:sts::111122223333:assumed-role/fleet-admins/achen@example.com":                                        "",
		"arn:aws:iam::111122223333:user/AWSReservedSSO_Admin_0a1b2c":                                                   "",
	} {
		c, err := ParseCaller(arn)
		if err != nil {
			t.Fatal(err)
		}
		if got := c.PermissionSet(); got != want {
			t.Errorf("%s: %q, want %q", arn, got, want)
		}
	}
}
