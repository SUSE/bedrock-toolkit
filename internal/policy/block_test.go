package policy

import (
	"slices"
	"strings"
	"testing"
)

func TestBlockMultipleExemptSets(t *testing.T) {
	single := Block([]string{"BedrockAdmin"})
	if got := ExemptPermissionSets(single); !slices.Equal(got, []string{"BedrockAdmin"}) {
		t.Fatalf("single exempt = %v", got)
	}
	multi := Block([]string{"BedrockAdmin", "AWSAdministratorAccess"})
	if got := ExemptPermissionSets(multi); !slices.Equal(got, []string{"BedrockAdmin", "AWSAdministratorAccess"}) {
		t.Fatalf("multi exempt = %v", got)
	}
	if !HasBlock(multi) {
		t.Fatalf("multi policy not recognized as block:\n%s", multi)
	}
	if len(multi) > 5120 {
		t.Fatalf("policy too large for SCP: %d chars", len(multi))
	}
}

func TestMergeBlock(t *testing.T) {
	other := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"*"}]}`

	got, changed, err := MergeBlock("", []string{"BedrockAdmin"}, "111122223333")
	if err != nil || !changed || !HasBlockFor(got, "111122223333") || HasBlockFor(got, "444455556666") {
		t.Fatalf("empty: %v %v\n%s", changed, err, got)
	}
	if ex := ExemptPermissionSets(got); !slices.Equal(ex, []string{"BedrockAdmin"}) {
		t.Errorf("exempt: %v", ex)
	}

	got, changed, err = MergeBlock(other, []string{"BedrockAdmin"}, "111122223333")
	if err != nil || !changed || !strings.Contains(got, "s3:GetObject") || !HasBlockFor(got, "111122223333") {
		t.Fatalf("keeps other statements: %v %v\n%s", changed, err, got)
	}

	// A second account is added to the same statement.
	two, changed, _ := MergeBlock(got, []string{"BedrockAdmin"}, "444455556666")
	if !changed || !HasBlockFor(two, "111122223333") || !HasBlockFor(two, "444455556666") || strings.Count(two, BlockSid) != 1 {
		t.Fatalf("second account:\n%s", two)
	}
	if _, changed, _ := MergeBlock(two, []string{"BedrockAdmin"}, "444455556666"); changed {
		t.Error("an account already covered changes the policy")
	}

	// Adding a second exempt permission set updates the existing statement while keeping both accounts.
	upgraded, changed, err := MergeBlock(two, []string{"BedrockAdmin", "AWSAdministratorAccess"}, "444455556666")
	if err != nil || !changed || !HasBlockFor(upgraded, "111122223333") || !HasBlockFor(upgraded, "444455556666") || strings.Count(upgraded, BlockSid) != 1 {
		t.Fatalf("upgraded exempt sets: %v %v\n%s", changed, err, upgraded)
	}
	if ex := ExemptPermissionSets(upgraded); !slices.Equal(ex, []string{"BedrockAdmin", "AWSAdministratorAccess"}) {
		t.Errorf("upgraded exempt: %v", ex)
	}
	if _, changed, _ := MergeBlock(upgraded, []string{"AWSAdministratorAccess", "BedrockAdmin"}, "111122223333"); changed {
		t.Error("same exempt sets in different order should not change the policy")
	}

	// A deny in every account (no aws:PrincipalAccount) already covers it, and updates if exempt sets differ.
	all := Block([]string{"BedrockAdmin"})
	if _, changed, _ := MergeBlock(all, []string{"BedrockAdmin"}, "111122223333"); changed {
		t.Error("an account-wide deny is changed")
	}
	allUpgraded, changed, err := MergeBlock(all, []string{"BedrockAdmin", "AWSAdministratorAccess"}, "111122223333")
	if err != nil || !changed || !HasBlockFor(allUpgraded, "999988887777") {
		t.Fatalf("account-wide upgrade should stay account-wide: %v %v\n%s", changed, err, allUpgraded)
	}

	if _, _, err := MergeBlock("not json", []string{"BedrockAdmin"}, "1"); err == nil {
		t.Error("bad document: no error")
	}
}

func TestMergeAssume(t *testing.T) {
	got, changed, err := MergeAssume("")
	if err != nil || !changed || !AllowsAssumePersonalRole(got) {
		t.Fatalf("%v %v\n%s", changed, err, got)
	}
	if _, changed, _ := MergeAssume(got); changed {
		t.Error("changed twice")
	}
}
