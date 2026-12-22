package iamrole

import (
	"slices"
	"testing"

	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

func TestTagDrift(t *testing.T) {
	have := map[string]string{
		policy.IDTag: "old",
		"empty":      "",
		"owner":      "qe",
		"pcw_ignore": "0",
	}
	want := map[string]string{
		policy.IDTag: "new",
		"empty":      "1",
		"missing":    "1",
		"owner":      "qe",
		"pcw_ignore": "1",
	}
	got := tagDrift(have, want)
	expected := []string{
		`tag empty "" → "1"`,
		"tag missing missing",
		`tag pcw_ignore "0" → "1"`,
	}
	if !slices.Equal(got, expected) {
		t.Fatalf("tagDrift = %q, want %q", got, expected)
	}
}
