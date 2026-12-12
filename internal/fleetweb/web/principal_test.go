package web

import "testing"

func TestFormatPrincipal(t *testing.T) {
	tests := []struct {
		name      string
		arn       string
		showARN   bool
		wantLabel string
		wantARN   string
	}{
		{
			name:      "iam user",
			arn:       "arn:aws:iam::084529495500:user/dko",
			showARN:   true,
			wantLabel: "dko · user · 084529495500",
			wantARN:   "arn:aws:iam::084529495500:user/dko",
		},
		{
			name:      "iam user with path",
			arn:       "arn:aws:iam::084529495500:user/eng/team/dko",
			showARN:   true,
			wantLabel: "dko · user · 084529495500",
			wantARN:   "arn:aws:iam::084529495500:user/eng/team/dko",
		},
		{
			name:      "plain role",
			arn:       "arn:aws:iam::111122223333:role/BedrockFleetReader",
			showARN:   true,
			wantLabel: "BedrockFleetReader · role · 111122223333",
			wantARN:   "arn:aws:iam::111122223333:role/BedrockFleetReader",
		},
		{
			name:      "role with path",
			arn:       "arn:aws:iam::111122223333:role/bedrock/readers/TeamReader",
			showARN:   true,
			wantLabel: "TeamReader · role · 111122223333",
			wantARN:   "arn:aws:iam::111122223333:role/bedrock/readers/TeamReader",
		},
		{
			name:      "sso role with reserved path",
			arn:       "arn:aws:iam::111122223333:role/aws-reserved/sso.amazonaws.com/AWSReservedSSO_AdminAccess_0a1b2c3d4e5f6a7b",
			showARN:   true,
			wantLabel: "AdminAccess (SSO) · 111122223333",
			wantARN:   "arn:aws:iam::111122223333:role/aws-reserved/sso.amazonaws.com/AWSReservedSSO_AdminAccess_0a1b2c3d4e5f6a7b",
		},
		{
			name:      "sso role with regional reserved path and underscores",
			arn:       "arn:aws:iam::111122223333:role/aws-reserved/sso.amazonaws.com/us-east-1/AWSReservedSSO_Fleet_Read_Only_0a1b2c3d",
			showARN:   true,
			wantLabel: "Fleet_Read_Only (SSO) · 111122223333",
			wantARN:   "arn:aws:iam::111122223333:role/aws-reserved/sso.amazonaws.com/us-east-1/AWSReservedSSO_Fleet_Read_Only_0a1b2c3d",
		},
		{
			name:      "sso wildcard role pattern",
			arn:       "arn:aws:iam::111122223333:role/AWSReservedSSO_AdminAccess_*",
			showARN:   true,
			wantLabel: "AdminAccess (SSO) · 111122223333",
			wantARN:   "arn:aws:iam::111122223333:role/AWSReservedSSO_AdminAccess_*",
		},
		{
			name:      "assumed sso role",
			arn:       "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_FleetAdmin_0a1b2c/achen@example.com",
			showARN:   true,
			wantLabel: "FleetAdmin (SSO) · 111122223333",
			wantARN:   "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_FleetAdmin_0a1b2c/achen@example.com",
		},
		{
			name:      "assumed plain role",
			arn:       "arn:aws:sts::444455556666:assumed-role/bedrock-reader/session-1",
			showARN:   true,
			wantLabel: "bedrock-reader · role · 444455556666",
			wantARN:   "arn:aws:sts::444455556666:assumed-role/bedrock-reader/session-1",
		},
		{
			name:      "account root",
			arn:       "arn:aws:iam::111122223333:root",
			showARN:   true,
			wantLabel: "root · 111122223333",
			wantARN:   "arn:aws:iam::111122223333:root",
		},
		{
			name:      "redacted for non-global admin hides account and arn",
			arn:       "arn:aws:iam::999988887777:user/dko",
			showARN:   false,
			wantLabel: "dko · user",
			wantARN:   "",
		},
		{
			name:      "redacted sso role hides account and arn",
			arn:       "arn:aws:iam::999988887777:role/aws-reserved/sso.amazonaws.com/AWSReservedSSO_AdminAccess_0a1b2c",
			showARN:   false,
			wantLabel: "AdminAccess (SSO)",
			wantARN:   "",
		},
		{
			name:      "malformed arn short",
			arn:       "arn:aws:iam::111122223333",
			showARN:   true,
			wantLabel: "arn:aws:iam::111122223333",
			wantARN:   "",
		},
		{
			name:      "malformed empty role",
			arn:       "arn:aws:iam::111122223333:role/",
			showARN:   true,
			wantLabel: "arn:aws:iam::111122223333:role/",
			wantARN:   "",
		},
		{
			name:      "non-arn string",
			arn:       "achen@example.com",
			showARN:   true,
			wantLabel: "achen@example.com",
			wantARN:   "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := formatPrincipal(tc.arn, tc.showARN)
			if got.Label != tc.wantLabel || got.ARN != tc.wantARN {
				t.Errorf("formatPrincipal(%q, %v) = %+v, want {Label:%q ARN:%q}",
					tc.arn, tc.showARN, got, tc.wantLabel, tc.wantARN)
			}
		})
	}
}

func TestArnAccount(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"arn:aws:iam::111122223333:user/dko", "111122223333"},
		{"arn:aws:sts::444455556666:assumed-role/Foo/bar", "444455556666"},
		{"arn:aws:iam::111122223333:root", "111122223333"},
		{"arn:aws:iam:::role/no-account", ""},
		{"not-an-arn", ""},
		{"arn:aws:iam::111122223333", ""},
	}
	for _, tc := range tests {
		if got := arnAccount(tc.in); got != tc.want {
			t.Errorf("arnAccount(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
