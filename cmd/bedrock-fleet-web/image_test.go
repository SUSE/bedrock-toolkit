package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// TestImagePathsIgnore keeps the image workflow's paths-ignore honest: no pattern may match a file
// the image is built from, or a commit that changes the image wouldn't publish it.
func TestImagePathsIgnore(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, ".github/workflows/image.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		On struct {
			Push struct {
				PathsIgnore []string `yaml:"paths-ignore"`
			} `yaml:"push"`
		} `yaml:"on"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	if len(wf.On.Push.PathsIgnore) == 0 {
		t.Fatal("image.yml has no on.push.paths-ignore")
	}
	var ignore []*regexp.Regexp
	for _, p := range wf.On.Push.PathsIgnore {
		ignore = append(ignore, githubGlob(p))
	}

	files := []string{"go.mod", "go.sum", "deploy/docker/Dockerfile", ".dockerignore", ".github/workflows/image.yml"}
	cmd := exec.Command("go", "list", "-deps", "-json", ".")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	dec := json.NewDecoder(strings.NewReader(string(out)))
	for {
		var pkg struct {
			Dir        string
			Standard   bool
			Module     *struct{ Main bool }
			GoFiles    []string
			EmbedFiles []string
		}
		if err := dec.Decode(&pkg); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if pkg.Standard || pkg.Module == nil || !pkg.Module.Main {
			continue
		}
		dir, err := filepath.Rel(root, pkg.Dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range append(pkg.GoFiles, pkg.EmbedFiles...) {
			files = append(files, filepath.ToSlash(filepath.Join(dir, f)))
		}
	}
	if len(files) < 10 {
		t.Fatalf("found only %d files in the image: is go list working?", len(files))
	}
	for _, f := range files {
		for i, re := range ignore {
			if re.MatchString(f) {
				t.Errorf("image.yml paths-ignore %q matches %s, which is in the image", wf.On.Push.PathsIgnore[i], f)
			}
		}
	}
}

// githubGlob compiles a GitHub Actions path filter: * matches within a directory, ** across them.
func githubGlob(p string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); i++ {
		switch {
		case strings.HasPrefix(p[i:], "**/"):
			b.WriteString("(.*/)?")
			i += 2
		case strings.HasPrefix(p[i:], "**"):
			b.WriteString(".*")
			i++
		case p[i] == '*':
			b.WriteString("[^/]*")
		case p[i] == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(p[i : i+1]))
		}
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}

func TestGithubGlob(t *testing.T) {
	for _, c := range []struct {
		glob, path string
		want       bool
	}{
		{"**/*.md", "README.md", true},
		{"**/*.md", "internal/x/doc.md", true},
		{"**/*_test.go", "cmd/a/main_test.go", true},
		{"**/*_test.go", "cmd/a/main.go", false},
		{"cmd/bedrock-fleet/**", "cmd/bedrock-fleet/main.go", true},
		{"cmd/bedrock-fleet/**", "cmd/bedrock-fleet-web/main.go", false},
		{"LICENSE", "internal/fleetweb/web/static/vendor/echarts/LICENSE", false},
	} {
		if got := githubGlob(c.glob).MatchString(c.path); got != c.want {
			t.Errorf("%s ~ %s = %v, want %v", c.glob, c.path, got, c.want)
		}
	}
}
