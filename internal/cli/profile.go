package cli

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/SUSE/bedrock-toolkit/internal/awsconf"
)

// HasAmbientCredentials reports whether the environment supplies AWS credentials without a named
// profile.
func HasAmbientCredentials() bool {
	for _, k := range []string{
		"AWS_ACCESS_KEY_ID",
		"AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI",
	} {
		if os.Getenv(k) != "" {
			return true
		}
	}
	return false
}

// HasDefaultProfile reports whether profiles contains the implicit "default" profile.
func HasDefaultProfile(profiles []awsconf.ProfileInfo) bool {
	for _, p := range profiles {
		if p.Name == "default" {
			return true
		}
	}
	return false
}

// ProfileOption is one selectable AWS profile with optional display metadata.
type ProfileOption struct {
	Name  string
	Label string
}

// ProfileOptions converts discovered profiles into selectable options using their default Summary.
func ProfileOptions(profiles []awsconf.ProfileInfo) []ProfileOption {
	out := make([]ProfileOption, len(profiles))
	for i, p := range profiles {
		out[i] = ProfileOption{Name: p.Name, Label: p.Summary()}
	}
	return out
}

// ProfilePicker configures interactive profile selection.
type ProfilePicker struct {
	In          io.Reader
	Err         io.Writer
	Interactive bool
	Heading     string // default "Configured AWS profiles:"
	Question    string // default "Select AWS profile (number or name)"
	Flag        string // default "--profile"
}

// PickProfile lists profiles on Err and prompts the user to pick one by 1-based number or exact
// profile name. When Interactive is false, it returns an error listing the profile names.
func PickProfile(opts ProfilePicker, profiles []ProfileOption) (string, error) {
	if len(profiles) == 0 {
		return "", nil
	}
	names := make([]string, len(profiles))
	for i, p := range profiles {
		names[i] = p.Name
	}
	flag := opts.Flag
	if flag == "" {
		flag = "--profile"
	}
	if !opts.Interactive {
		if flag == "--profile" {
			return "", fmt.Errorf("no AWS profile specified: pass --profile or set $AWS_PROFILE (configured profiles: %s)", strings.Join(names, ", "))
		}
		return "", fmt.Errorf("no AWS profile specified: pass %s (configured profiles: %s)", flag, strings.Join(names, ", "))
	}
	heading := opts.Heading
	if heading == "" {
		heading = "Configured AWS profiles:"
	}
	question := opts.Question
	if question == "" {
		question = "Select AWS profile (number or name)"
	}
	_, _ = fmt.Fprintln(opts.Err, heading)
	for i, p := range profiles {
		if p.Label != "" {
			_, _ = fmt.Fprintf(opts.Err, "  %d) %s (%s)\n", i+1, p.Name, p.Label)
		} else {
			_, _ = fmt.Fprintf(opts.Err, "  %d) %s\n", i+1, p.Name)
		}
	}
	prompter := NewPrompter(opts.In, opts.Err)
	for {
		ans, err := prompter.Ask(question, "1")
		if err != nil {
			return "", err
		}
		if n, err := strconv.Atoi(ans); err == nil && n >= 1 && n <= len(profiles) {
			return profiles[n-1].Name, nil
		}
		for _, p := range profiles {
			if p.Name == ans {
				return p.Name, nil
			}
		}
		_, _ = fmt.Fprintf(opts.Err, "Enter a number from 1 to %d, or a profile name.\n", len(profiles))
	}
}
