package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/SUSE/bedrock-toolkit/internal/awsconf"
)

func TestHasAmbientCredentials(t *testing.T) {
	vars := []string{
		"AWS_ACCESS_KEY_ID",
		"AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI",
	}
	for _, v := range vars {
		t.Setenv(v, "")
	}
	if HasAmbientCredentials() {
		t.Fatal("expected false with empty env")
	}
	for _, v := range vars {
		t.Run(v, func(t *testing.T) {
			t.Setenv(v, "set")
			if !HasAmbientCredentials() {
				t.Fatalf("expected true when %s is set", v)
			}
		})
	}
}

func TestPickProfileInteractiveByNumberAndName(t *testing.T) {
	opts := ProfileOptions([]awsconf.ProfileInfo{
		{Name: "admin", Kind: "SSO", Account: "111122223333", Region: "us-east-1"},
		{Name: "dev", Kind: "access key", Region: "eu-central-1"},
	})

	// Select by 1-based number.
	var errBuf bytes.Buffer
	got, err := PickProfile(ProfilePicker{
		In:          strings.NewReader("2\n"),
		Err:         &errBuf,
		Interactive: true,
	}, opts)
	if err != nil || got != "dev" {
		t.Fatalf("by number: got %q, err %v\n%s", got, err, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "1) admin (SSO, account 111122223333, us-east-1)") ||
		!strings.Contains(errBuf.String(), "2) dev (access key, eu-central-1)") {
		t.Errorf("unexpected prompt output:\n%s", errBuf.String())
	}

	// Select by profile name after invalid input.
	errBuf.Reset()
	got, err = PickProfile(ProfilePicker{
		In:          strings.NewReader("99\nadmin\n"),
		Err:         &errBuf,
		Interactive: true,
	}, opts)
	if err != nil || got != "admin" {
		t.Fatalf("by name: got %q, err %v\n%s", got, err, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "Enter a number from 1 to 2") {
		t.Errorf("expected retry message:\n%s", errBuf.String())
	}

	// Empty input selects default "1".
	errBuf.Reset()
	got, err = PickProfile(ProfilePicker{
		In:          strings.NewReader("\n"),
		Err:         &errBuf,
		Interactive: true,
	}, opts)
	if err != nil || got != "admin" {
		t.Fatalf("default: got %q, err %v", got, err)
	}
}

func TestPickProfileNonInteractive(t *testing.T) {
	opts := ProfileOptions([]awsconf.ProfileInfo{
		{Name: "admin", Kind: "SSO"},
		{Name: "dev", Kind: "access key"},
	})
	var errBuf bytes.Buffer
	got, err := PickProfile(ProfilePicker{
		In:          strings.NewReader("1\n"),
		Err:         &errBuf,
		Interactive: false,
	}, opts)
	if err == nil || got != "" {
		t.Fatalf("expected error, got %q, %v", got, err)
	}
	if !strings.Contains(err.Error(), "admin, dev") || !strings.Contains(err.Error(), "--profile") {
		t.Errorf("unexpected error: %v", err)
	}
	if errBuf.Len() != 0 {
		t.Errorf("expected no prompt output in non-interactive mode, got %q", errBuf.String())
	}
}
