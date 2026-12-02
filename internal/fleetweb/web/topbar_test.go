package web

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
)

func TestSearchAPIScope(t *testing.T) {
	a := kpiApp(t)
	if code, _, _ := a.get(t, "/api/search", nil); code != http.StatusUnauthorized {
		t.Errorf("signed out: %d, want 401", code)
	}
	labels := func(groups ...string) map[string]string {
		code, body, h := a.get(t, "/api/search", signIn(t, groups...))
		if code != http.StatusOK || !strings.Contains(h.Get("Cache-Control"), "no-store") {
			t.Fatalf("%v: %d %q", groups, code, h.Get("Cache-Control"))
		}
		var res struct{ Items []searchItem }
		if err := json.Unmarshal([]byte(body), &res); err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, it := range res.Items {
			out[it.Kind+" "+it.Label] = it.Href
		}
		return out
	}
	all := labels("idp-admins")
	for k, href := range map[string]string{
		"Setup a1":                "/setups/111122223333/a1",
		"Setup b1":                "/setups/444455556666/b1",
		"Account 444455556666":    "/setups?account=444455556666",
		"User near@example.com":   "/users?account=444455556666&id=b1#find=near%40example.com",
		"Model claude-sonnet-4":   "/models#find=claude-sonnet-4",
		"User paused@example.com": "/users?account=111122223333&id=a1#find=paused%40example.com",
		"Account 111122223333":    "/setups?account=111122223333",
		"User bsmith@example.com": "/users?account=444455556666&id=b1#find=bsmith%40example.com",
		"User achen@example.com":  "/users?account=111122223333&id=a1#find=achen%40example.com",
		"User low@example.com":    "/users?account=111122223333&id=a1#find=low%40example.com",
	} {
		if all[k] != href {
			t.Errorf("global %s: %q, want %q", k, all[k], href)
		}
	}
	team := labels("idp-team-a")
	for k := range team {
		if strings.Contains(k, "b1") || strings.Contains(k, "444455556666") || strings.Contains(k, "near@") || strings.Contains(k, "bsmith@") {
			t.Errorf("team-a admin sees %s", k)
		}
	}
	if team["Setup a1"] == "" || team["User paused@example.com"] == "" {
		t.Errorf("team-a admin misses its own: %v", team)
	}
}

func TestTopBarAttentionAndScope(t *testing.T) {
	a := kpiApp(t)
	for _, c := range []struct {
		groups    []string
		want, not []string
	}{
		{[]string{"idp-admins"}, []string{
			`<span class="badge" aria-hidden="true">4</span>`,
			`href="/setups?reporting=stale">`, "1 setup with no report for over 24 h",
			`href="/users?status=paused">`, "1 user paused",
			`href="/users?dir=desc&amp;sort=limit-used&amp;status=near">`, "2 users near the limit",
			`>Global admin<`}, nil},
		{[]string{"idp-team-a"}, []string{`<span class="badge" aria-hidden="true">2</span>`, "1 user paused", "1 user near the limit", ">Group: team-a<"},
			[]string{"reporting=stale", ">Global admin<"}},
		{[]string{"idp-team-a", "idp-team-b"}, []string{">Group: team-a &#43;1<", `title="Group admin: team-a, team-b"`}, nil},
	} {
		_, page, _ := a.get(t, "/", signIn(t, c.groups...))
		for _, w := range c.want {
			if !strings.Contains(page, w) {
				t.Errorf("%v: no %s", c.groups, w)
			}
		}
		for _, w := range c.not {
			if strings.Contains(page, w) {
				t.Errorf("%v: has %s", c.groups, w)
			}
		}
	}

	a = newApp(t)
	if _, page, _ := a.get(t, "/", signIn(t, "idp-admins")); strings.Contains(page, `id="attn"`) {
		t.Error("Needs attention shown with nothing to attend to")
	}
}

func TestTopBarCountsStoppedSetups(t *testing.T) {
	a := kpiApp(t)
	snap := a.data.snap
	// a1 still reports, but its daily run last wrote usage 5 days ago.
	a1 := *snap.Usage["2026-05"][fleet.Key("111122223333", "a1")]
	a1.UpdatedAt = now.Add(-5 * 24 * time.Hour).Format(time.RFC3339)
	snap.Usage["2026-05"][fleet.Key("111122223333", "a1")] = &a1
	for _, c := range []struct {
		groups    []string
		want, not []string
	}{
		// b1 is stale, so it's counted once, as stale, and not again as stopped.
		{[]string{"idp-admins"}, []string{`<span class="badge" aria-hidden="true">5</span>`,
			`href="/setups?reporting=stopped">`, "1 setup stopped sending daily usage", "1 setup with no report for over 24 h"}, nil},
		{[]string{"idp-team-a"}, []string{`<span class="badge" aria-hidden="true">3</span>`, "1 setup stopped sending daily usage"},
			[]string{"reporting=stale"}},
	} {
		_, page, _ := a.get(t, "/", signIn(t, c.groups...))
		for _, w := range c.want {
			if !strings.Contains(page, w) {
				t.Errorf("%v: no %s", c.groups, w)
			}
		}
		for _, w := range c.not {
			if strings.Contains(page, w) {
				t.Errorf("%v: has %s", c.groups, w)
			}
		}
	}
	_, page, _ := a.get(t, "/setups?reporting=stopped", signIn(t, "idp-admins"))
	if body := mainTable(page); !strings.Contains(body, ">a1<") || strings.Contains(body, ">b1<") || !strings.Contains(body, "daily run stopped") {
		t.Errorf("stopped filter:\n%s", body)
	}
	if !strings.Contains(page, `<option value="stopped" selected>`) {
		t.Error("stopped not selected in the Reporting filter")
	}
	_, page, _ = a.get(t, "/setups?reporting=stopped", signIn(t, "idp-team-b"))
	if !strings.Contains(page, "No stopped setups") {
		t.Errorf("team-b stopped:\n%s", mainTable(page))
	}
}

var (
	crumbsRE = regexp.MustCompile(`(?s)<div class="crumbs">(.*?)</div>`)
	h1RE     = regexp.MustCompile(`(?s)<h1>(.*?)</h1>`)
	chipRE   = regexp.MustCompile(`<span class="scope"[^>]*><span aria-hidden="true">([^<]*)</span>`)
	tagRE    = regexp.MustCompile(`<[^>]*>`)
)

// TestTopBarNamesPlaceAndScope: top-level pages have no breadcrumbs (the sidebar and H1 already
// name the page), deeper pages show a trail back to their parent, and the pill is the scope chip,
// the same on every page of a role, never the page's name.
func TestTopBarNamesPlaceAndScope(t *testing.T) {
	a := newApp(t)
	snap := snapshot()
	snap.Reports[1].People[0].Role = "bedrock-user-b1-bsmith"
	a.data.snap = snap
	text := func(s string) string { return strings.Join(strings.Fields(tagRE.ReplaceAllString(s, " ")), " ") }
	for _, c := range []struct {
		name   string
		cookie *http.Cookie
		chip   string
		pages  map[string]string // path: its crumbs
	}{
		{"global admin", signIn(t, "idp-admins"), "Global admin", map[string]string{
			"/": "", "/setups": "", "/groups": "", "/users": "", "/regions": "", "/models": "", "/products": "",
			"/spend": "", "/access": "", "/audit": "",
			"/setups/444455556666/b1": "Setups / b1", "/profile": ""}},
		{"group admin", signIn(t, "idp-team-a"), "Group: team-a", map[string]string{
			"/": "", "/setups": "", "/users": "", "/setups/111122223333/a1": "Setups / a1", "/profile": ""}},
		{"account admin", signIn(t, "idp-acct-b"), "Account: 444455556666", map[string]string{
			"/": "", "/setups": "", "/users": "", "/setups/444455556666/b1": "Setups / b1", "/profile": ""}},
		{"Bedrock user", signIn(t, "bedrock-user-b1-bsmith"), "Bedrock user · b1", map[string]string{"/me": "", "/profile": ""}},
	} {
		for path, crumbs := range c.pages {
			code, body, _ := a.get(t, path, c.cookie)
			if code != http.StatusOK {
				t.Errorf("%s %s: %d", c.name, path, code)
				continue
			}
			got, h1 := text(crumbsRE.FindStringSubmatch(body)[1]), text(h1RE.FindStringSubmatch(body)[1])
			if got != crumbs || got == h1 {
				t.Errorf("%s %s: crumbs %q (H1 %q), want %q", c.name, path, got, h1, crumbs)
			}
			if m := chipRE.FindStringSubmatch(body); m == nil || m[1] != c.chip {
				t.Errorf("%s %s: scope chip %v, want %q", c.name, path, m, c.chip)
			}
			for _, want := range []string{`id="histnav"`, `id="hist-back" aria-label="Back"`, `id="hist-fwd" aria-label="Forward"`} {
				if !strings.Contains(body, want) {
					t.Errorf("%s %s: missing history control %s", c.name, path, want)
				}
			}
			if hi, ci := strings.Index(body, `id="histnav"`), strings.Index(body, `<div class="crumbs">`); hi < 0 || ci < 0 || hi > ci {
				t.Errorf("%s %s: expected histnav on the left before crumbs (histnav=%d, crumbs=%d)", c.name, path, hi, ci)
			}
		}
	}
	// A Bedrock user's sidebar: only My usage. Your profile lives in the account menu alone, for
	// every role.
	_, body, _ := a.get(t, "/me", signIn(t, "bedrock-user-b1-bsmith"))
	nav := regexp.MustCompile(`(?s)<nav aria-label="Main">(.*?)</nav>`).FindStringSubmatch(body)[1]
	if links := regexp.MustCompile(`href="(/[a-z]*)`).FindAllStringSubmatch(nav, -1); len(links) != 1 || links[0][1] != "/me" {
		t.Errorf("Bedrock user's sidebar: %v", links)
	}
	_, shown, _ := strings.Cut(body, "</head>")
	if n := strings.Count(text(shown), "My usage"); n != 2 {
		t.Errorf("My usage is named %d times, want twice: in the sidebar and the H1", n)
	}
	for _, c := range []struct{ name, path, caller string }{
		{"Bedrock user", "/me", "bedrock-user-b1-bsmith"},
		{"global admin", "/", "idp-admins"},
	} {
		_, body, _ := a.get(t, c.path, signIn(t, c.caller))
		_, shown, _ := strings.Cut(body, "</head>")
		if n := strings.Count(shown, `href="/profile"`); n != 1 {
			t.Errorf("%s: %d links to Your profile, want one, in the account menu", c.name, n)
		}
	}
}

func TestPageHeadingsAndTitles(t *testing.T) {
	a := newApp(t)
	titleRE := regexp.MustCompile(`<title>(.*?)</title>`)
	text := func(s string) string { return strings.Join(strings.Fields(tagRE.ReplaceAllString(s, " ")), " ") }
	want := map[string]string{
		"/":               "Usage overview",
		"/setups":         "Setups",
		"/groups":         "Groups",
		"/users":          "Users",
		"/regions":        "Regions",
		"/models":         "Models",
		"/products":       "Products",
		"/spend":          "Spend",
		"/spend?by=month": "Spend",
		"/access":         "Access",
		"/audit":          "Sign-ins",
	}
	for _, caller := range []string{"idp-admins", "idp-team-a", "idp-acct-b"} {
		c := signIn(t, caller)
		for path, heading := range want {
			if (path == "/access" || path == "/audit") && caller != "idp-admins" {
				continue
			}
			if path == "/groups" && caller == "idp-acct-b" {
				continue
			}
			code, body, _ := a.get(t, path, c)
			if code != http.StatusOK {
				t.Errorf("%s %s: %d", caller, path, code)
				continue
			}
			if got := text(h1RE.FindStringSubmatch(body)[1]); got != heading {
				t.Errorf("%s %s: H1 %q, want %q", caller, path, got, heading)
			}
			if got := titleRE.FindStringSubmatch(body)[1]; got != heading+" · Bedrock fleet" {
				t.Errorf("%s %s: title %q, want %q", caller, path, got, heading+" · Bedrock fleet")
			}
		}
	}
}
