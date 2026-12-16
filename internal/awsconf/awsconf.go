// Package awsconf reads and edits the AWS CLI config file (~/.aws/config) line by line, so that
// everything outside the edited profile stays exactly as it was.
package awsconf

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Path returns the config file the AWS CLI and SDKs use: $AWS_CONFIG_FILE, else ~/.aws/config.
func Path() (string, error) {
	if p := os.Getenv("AWS_CONFIG_FILE"); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".aws", "config"), nil
}

// CredentialsPath is the shared credentials file: $AWS_SHARED_CREDENTIALS_FILE, else
// ~/.aws/credentials.
func CredentialsPath() (string, error) {
	if p := os.Getenv("AWS_SHARED_CREDENTIALS_FILE"); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".aws", "credentials"), nil
}

// Section is one [header] block. Start is the header line; End is one past its last key line
// (trailing blank and comment lines belong to the next section).
type Section struct {
	Header     string // text between the brackets, trimmed
	Start, End int
	Keys       map[string]string
}

// Profile returns the profile name of a section header, or "" when it is not a profile
// ([default] is "default"; [sso-session x] and [services x] are not profiles).
func (s *Section) Profile() string {
	if s.Header == "default" {
		return "default"
	}
	if name, ok := strings.CutPrefix(s.Header, "profile "); ok {
		return strings.TrimSpace(name)
	}
	return ""
}

// IsSSO reports whether the profile signs in with SSO (bedrock login or aws sso login).
func (s *Section) IsSSO() bool {
	return s.Keys["sso_session"] != "" || s.Keys["sso_start_url"] != ""
}

// File is a parsed config file.
type File struct {
	Lines    []string
	Sections []*Section
}

// Read parses path; a missing file is an empty File.
func Read(path string) (*File, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return Parse(""), nil
	}
	if err != nil {
		return nil, err
	}
	return Parse(string(b)), nil
}

// Parse parses config file text.
func Parse(text string) *File {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	f := &File{}
	if text != "" {
		f.Lines = strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	}
	var cur *Section
	for i, line := range f.Lines {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]"):
			cur = &Section{Header: strings.TrimSpace(t[1 : len(t)-1]), Start: i, End: i + 1, Keys: map[string]string{}}
			f.Sections = append(f.Sections, cur)
		case cur == nil || t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, ";"):
		default:
			cur.End = i + 1
			indented := strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
			if k, v, ok := strings.Cut(t, "="); ok && !indented {
				cur.Keys[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
	}
	return f
}

// Profile returns the section of a profile, or nil.
func (f *File) Profile(name string) *Section {
	for _, s := range f.Sections {
		if s.Profile() == name {
			return s
		}
	}
	return nil
}

// SSOProfiles returns the names of the profiles that sign in with SSO.
func (f *File) SSOProfiles() []string {
	var out []string
	for _, s := range f.Sections {
		if p := s.Profile(); p != "" && s.IsSSO() {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// ProfileInfo describes one configured AWS profile across config and credentials files.
type ProfileInfo struct {
	Name       string
	Account    string // from sso_account_id or role_arn
	Region     string
	Kind       string // "SSO", "role", "access key", "credential process", or ""
	RoleArn    string
	Source     string
	SSOSession string
}

// Summary returns concise display metadata (for example "SSO, account 111122223333, us-east-1").
func (p ProfileInfo) Summary() string {
	var parts []string
	if p.Kind != "" {
		parts = append(parts, p.Kind)
	}
	if p.Account != "" {
		parts = append(parts, "account "+p.Account)
	}
	if p.Region != "" {
		parts = append(parts, p.Region)
	}
	return strings.Join(parts, ", ")
}

// Discover reads the AWS config and shared credentials files and returns all configured profiles,
// deduplicated and sorted by name.
func Discover() ([]ProfileInfo, error) {
	cfgPath, err := Path()
	if err != nil {
		return nil, err
	}
	cfg, err := Read(cfgPath)
	if err != nil {
		return nil, err
	}
	credsPath, err := CredentialsPath()
	if err != nil {
		return nil, err
	}
	creds, err := Read(credsPath)
	if err != nil {
		return nil, err
	}
	return Profiles(cfg, creds), nil
}

// Profiles merges profiles from a parsed config file and shared credentials file, deduplicated and
// sorted by name. Either file may be nil.
func Profiles(cfg, creds *File) []ProfileInfo {
	byName := map[string]*ProfileInfo{}
	if cfg != nil {
		for _, s := range cfg.Sections {
			name := s.Profile()
			if name == "" {
				continue
			}
			info := byName[name]
			if info == nil {
				info = &ProfileInfo{Name: name}
				byName[name] = info
			}
			if r := s.Keys["region"]; r != "" {
				info.Region = r
			} else if r := s.Keys["sso_region"]; r != "" && info.Region == "" {
				info.Region = r
			} else if sess := s.Keys["sso_session"]; sess != "" && info.Region == "" {
				if sec := cfg.Section("sso-session " + sess); sec != nil && sec.Keys["sso_region"] != "" {
					info.Region = sec.Keys["sso_region"]
				}
			}
			if acct := s.Keys["sso_account_id"]; acct != "" {
				info.Account = acct
			} else if acct := arnAccount(s.Keys["role_arn"]); acct != "" && info.Account == "" {
				info.Account = acct
			}
			if s.Keys["role_arn"] != "" {
				info.RoleArn = s.Keys["role_arn"]
			}
			if s.Keys["source_profile"] != "" {
				info.Source = s.Keys["source_profile"]
			}
			if s.Keys["sso_session"] != "" {
				info.SSOSession = s.Keys["sso_session"]
			}
			switch {
			case s.IsSSO():
				info.Kind = "SSO"
			case s.Keys["role_arn"] != "":
				info.Kind = "role"
			case s.Keys["credential_process"] != "":
				info.Kind = "credential process"
			case s.Keys["aws_access_key_id"] != "" && info.Kind == "":
				info.Kind = "access key"
			}
		}
	}
	if creds != nil {
		for _, s := range creds.Sections {
			name := strings.TrimSpace(s.Header)
			if name == "" {
				continue
			}
			info := byName[name]
			if info == nil {
				info = &ProfileInfo{Name: name}
				byName[name] = info
			}
			if info.Kind == "" && s.Keys["aws_access_key_id"] != "" {
				info.Kind = "access key"
			}
			if info.Region == "" && s.Keys["region"] != "" {
				info.Region = s.Keys["region"]
			}
		}
	}
	out := make([]ProfileInfo, 0, len(byName))
	for _, info := range byName {
		out = append(out, *info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func arnAccount(arn string) string {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) == 6 && parts[0] == "arn" && parts[4] != "" {
		return parts[4]
	}
	return ""
}

// KV is one key = value line.
type KV struct{ Key, Value string }

// Block renders a profile block, without inline comments.
func Block(name string, kvs []KV) []string {
	h := "[profile " + name + "]"
	if name == "default" {
		h = "[default]"
	}
	out := []string{h}
	for _, kv := range kvs {
		out = append(out, kv.Key+" = "+kv.Value)
	}
	return out
}

// Section returns the section with a header, such as "sso-session work", or nil.
func (f *File) Section(header string) *Section {
	for _, s := range f.Sections {
		if s.Header == header {
			return s
		}
	}
	return nil
}

// SetProfile replaces the profile's block, or appends it after a blank line.
func (f *File) SetProfile(name string, kvs []KV) {
	f.set(f.Profile(name), Block(name, kvs))
}

// SetSection replaces the block of a section, such as "sso-session work" or a credentials file
// profile, or appends it after a blank line.
func (f *File) SetSection(header string, kvs []KV) {
	block := []string{"[" + header + "]"}
	for _, kv := range kvs {
		block = append(block, kv.Key+" = "+kv.Value)
	}
	f.set(f.Section(header), block)
}

func (f *File) set(s *Section, block []string) {
	var lines []string
	if s != nil {
		lines = append(lines, f.Lines[:s.Start]...)
		lines = append(lines, block...)
		lines = append(lines, f.Lines[s.End:]...)
	} else {
		lines = append(lines, f.Lines...)
		if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) != "" {
			lines = append(lines, "")
		}
		lines = append(lines, block...)
	}
	*f = *Parse(strings.Join(lines, "\n"))
}

// String returns the file text, ending in a newline.
func (f *File) String() string {
	if len(f.Lines) == 0 {
		return ""
	}
	return strings.Join(f.Lines, "\n") + "\n"
}

// Write saves the file. When the file already exists, its previous content is first copied to
// path + ".bak".
func (f *File) Write(path string) (backup string, err error) {
	mode := os.FileMode(0o600)
	if old, err := os.ReadFile(path); err == nil {
		backup = path + ".bak"
		if err := os.WriteFile(backup, old, 0o600); err != nil {
			return "", fmt.Errorf("writing backup: %w", err)
		}
		if st, err := os.Stat(path); err == nil {
			mode = st.Mode().Perm()
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(f.String()), mode); err != nil {
		return "", err
	}
	return backup, os.Rename(tmp, path)
}
