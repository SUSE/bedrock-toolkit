package admincli

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/SUSE/bedrock-toolkit/internal/account"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

func TestBlockStatusFromRoles(t *testing.T) {
	const acct = "111122223333"

	t.Run("detects single legacy exempt set", func(t *testing.T) {
		deny, _, err := policy.MergeBlock("", []string{"BedrockAdmin"}, acct)
		if err != nil {
			t.Fatal(err)
		}
		roles := []account.SSORole{
			{PermissionSet: "AWSAdministratorAccess", Inline: deny, Managed: []string{"AdministratorAccess"}},
			{PermissionSet: "BedrockAdmin", Managed: []string{"AdministratorAccess"}},
			{PermissionSet: "Developer", Inline: deny},
		}
		v := blockStatusFromRoles(acct, roles, nil)
		if !slices.Equal(v.AdminPermissionSets, []string{"BedrockAdmin"}) {
			t.Fatalf("AdminPermissionSets = %v, want [BedrockAdmin]", v.AdminPermissionSets)
		}
		byName := map[string]BlockPermissionSet{}
		for _, p := range v.PermissionSets {
			byName[p.Name] = p
		}
		if byName["BedrockAdmin"].Deny != "exempt" || !byName["BedrockAdmin"].AssumeRole {
			t.Errorf("BedrockAdmin = %+v", byName["BedrockAdmin"])
		}
		if byName["AWSAdministratorAccess"].Deny != "yes" || !byName["AWSAdministratorAccess"].AssumeRole {
			t.Errorf("AWSAdministratorAccess = %+v", byName["AWSAdministratorAccess"])
		}
		if byName["Developer"].Deny != "yes" || byName["Developer"].AssumeRole {
			t.Errorf("Developer = %+v", byName["Developer"])
		}
	})

	t.Run("detects multiple exempt sets", func(t *testing.T) {
		deny, _, err := policy.MergeBlock("", []string{"BedrockAdmin", "AWSAdministratorAccess"}, acct)
		if err != nil {
			t.Fatal(err)
		}
		roles := []account.SSORole{
			{PermissionSet: "AWSAdministratorAccess", Managed: []string{"AdministratorAccess"}},
			{PermissionSet: "AWSPowerUserAccess", Inline: deny, Managed: []string{"PowerUserAccess"}},
			{PermissionSet: "BedrockAdmin", Managed: []string{"AdministratorAccess"}},
			{PermissionSet: "BedrockUser", Inline: deny},
		}
		v := blockStatusFromRoles(acct, roles, nil)
		if !slices.Equal(v.AdminPermissionSets, []string{"BedrockAdmin", "AWSAdministratorAccess"}) {
			t.Fatalf("AdminPermissionSets = %v", v.AdminPermissionSets)
		}
		byName := map[string]BlockPermissionSet{}
		for _, p := range v.PermissionSets {
			byName[p.Name] = p
		}
		for _, exempt := range []string{"AWSAdministratorAccess", "BedrockAdmin"} {
			if byName[exempt].Deny != "exempt" || !byName[exempt].AssumeRole {
				t.Errorf("%s = %+v, want exempt + AssumeRole=true", exempt, byName[exempt])
			}
		}
		if byName["AWSPowerUserAccess"].Deny != "yes" || !byName["AWSPowerUserAccess"].AssumeRole {
			t.Errorf("AWSPowerUserAccess = %+v", byName["AWSPowerUserAccess"])
		}
		var buf bytes.Buffer
		if err := writeBlockStatus(&buf, v); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(buf.String(), "admin permission sets BedrockAdmin, AWSAdministratorAccess") {
			t.Errorf("unexpected header:\n%s", buf.String())
		}
	})

	t.Run("no existing deny falls back to defaults", func(t *testing.T) {
		roles := []account.SSORole{
			{PermissionSet: "AWSAdministratorAccess", Managed: []string{"AdministratorAccess"}},
			{PermissionSet: "AWSPowerUserAccess", Managed: []string{"PowerUserAccess"}},
		}
		v := blockStatusFromRoles(acct, roles, nil)
		if !slices.Equal(v.AdminPermissionSets, []string{"BedrockAdmin", "AWSAdministratorAccess"}) {
			t.Fatalf("AdminPermissionSets = %v", v.AdminPermissionSets)
		}
		if v.PermissionSets[0].Deny != "exempt" || v.PermissionSets[1].Deny != "no" {
			t.Fatalf("PermissionSets = %+v", v.PermissionSets)
		}
	})
}

func TestBlockPolicyLockoutChecks(t *testing.T) {
	defaults := []string{"BedrockAdmin", "AWSAdministratorAccess"}

	t.Run("errors when no exempt set exists in account", func(t *testing.T) {
		caller := "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_OrgAdmin_0a1b/achen@example.com"
		warn, err := account.CheckBlockPolicyLockout([]string{"OrgAdmin", "Developer"}, defaults, caller)
		if warn != "" || err == nil {
			t.Fatalf("warn=%q err=%v, want error", warn, err)
		}
		for _, want := range []string{"BedrockAdmin, AWSAdministratorAccess", "OrgAdmin", "--admin-permission-set", "admin-guide.md#admin-permissions"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error missing %q: %v", want, err)
			}
		}
	})

	t.Run("warns when caller SSO set is not exempt", func(t *testing.T) {
		caller := "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_AWSPowerUserAccess_0a1b/achen@example.com"
		warn, err := account.CheckBlockPolicyLockout([]string{"AWSAdministratorAccess", "AWSPowerUserAccess"}, defaults, caller)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		for _, want := range []string{"AWSPowerUserAccess", "after the block, run bedrock-admin as AWSAdministratorAccess"} {
			if !strings.Contains(warn, want) {
				t.Errorf("warn missing %q: %q", want, warn)
			}
		}
	})

	t.Run("clean when caller uses an exempt set", func(t *testing.T) {
		caller := "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_AWSAdministratorAccess_0a1b/achen@example.com"
		warn, err := account.CheckBlockPolicyLockout([]string{"AWSAdministratorAccess", "AWSPowerUserAccess"}, defaults, caller)
		if warn != "" || err != nil {
			t.Fatalf("warn=%q err=%v, want clean", warn, err)
		}
	})

	t.Run("clean when non-SSO caller and exempt set exists", func(t *testing.T) {
		caller := "arn:aws:iam::111122223333:user/admin"
		warn, err := account.CheckBlockPolicyLockout([]string{"BedrockAdmin"}, defaults, caller)
		if warn != "" || err != nil {
			t.Fatalf("warn=%q err=%v, want clean", warn, err)
		}
	})
}

func TestBlockInstructionsMultipleSets(t *testing.T) {
	got := account.Instructions("bedrock-block-policy.json", "111122223333", []string{"BedrockAdmin", "AWSAdministratorAccess"})
	for _, want := range []string{
		"--admin-permission-set BedrockAdmin --admin-permission-set AWSAdministratorAccess",
		"except BedrockAdmin, AWSAdministratorAccess",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("instructions missing %q:\n%s", want, got)
		}
	}
}
