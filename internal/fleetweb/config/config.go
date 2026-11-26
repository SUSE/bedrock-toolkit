// Package config reads the fleet web app's settings: a YAML file named by BEDROCK_FLEET_CONFIG, then
// BEDROCK_FLEET_* environment variables, which win. A secret can also be read from a file named by
// the variable with _FILE appended (BEDROCK_FLEET_SESSION_SECRET_FILE).
package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Config is the app's settings.
type Config struct {
	// Listen is the address to serve on (default :8080).
	Listen string `yaml:"listen"`
	// BaseURL is the app's external URL, for the OIDC redirect and the CSRF origin check.
	BaseURL string `yaml:"base_url"`
	Bucket  string `yaml:"bucket"`
	// Region is the bucket's region (default: asked from S3).
	Region string `yaml:"region"`
	// DatabaseURL is postgres://… or sqlite:<path>; DatabasePassword, if set, replaces its password.
	DatabaseURL string `yaml:"database_url"`
	// DatabaseIAMAuth signs in to PostgreSQL on RDS or Aurora with short-lived IAM tokens instead
	// of a password: the URL names the user and needs TLS.
	DatabaseIAMAuth  bool   `yaml:"database_iam_auth"`
	DatabasePassword string `yaml:"-"`
	// QueueURL is the SQS queue of the bucket's events; when empty and DiscoverQueue is true, the
	// queue fleet init --events tagged is used if there is one.
	QueueURL       string        `yaml:"queue_url"`
	DiscoverQueue  *bool         `yaml:"discover_queue"`
	PullInterval   time.Duration `yaml:"pull_interval"`
	ResyncInterval time.Duration `yaml:"resync_interval"`
	OIDC           OIDC          `yaml:"oidc"`
	// GlobalIdPGroups are the IdP groups of the global admins, who see every setup.
	GlobalIdPGroups []string      `yaml:"global_idp_groups"`
	SessionSecret   string        `yaml:"-"`
	SessionTTL      time.Duration `yaml:"session_ttl"`
	// GroupRefresh is how often a signed-in admin's IdP groups are checked again.
	GroupRefresh time.Duration `yaml:"group_refresh"`
	// DevIdPGroups replaces the IdP with a local sign-in in these groups: only on the loopback.
	DevIdPGroups []string `yaml:"dev_idp_groups"`
	// AccountNames are names shown next to account IDs (account ID -> name). The app has no
	// Organizations rights, so they are configured.
	AccountNames map[string]string `yaml:"account_names"`
	// AuditRetentionSpec is how long sign-in events are kept: a Go duration or days ("365d"); "0"
	// keeps them forever. AuditRetention is it parsed (0: forever).
	AuditRetentionSpec string        `yaml:"audit_retention"`
	AuditRetention     time.Duration `yaml:"-"`
	// TrustedProxies are the proxies (CIDRs or addresses) whose X-Forwarded-For is believed;
	// none by default, so a client can't choose the address the audit log records.
	TrustedProxies []string       `yaml:"trusted_proxies"`
	Proxies        []netip.Prefix `yaml:"-"`
}

// OIDC is the identity provider.
type OIDC struct {
	Issuer       string   `yaml:"issuer"`
	ClientID     string   `yaml:"client_id"`
	ClientSecret string   `yaml:"-"`
	Scopes       []string `yaml:"scopes"`
	GroupsClaim  string   `yaml:"groups_claim"`
	// IdPLogout makes Sign out end the IdP session too (RP-initiated logout).
	IdPLogout bool `yaml:"idp_logout"`
}

const prefix = "BEDROCK_FLEET_"

// Load reads the file named by BEDROCK_FLEET_CONFIG, if any, then the environment, and checks the result.
func Load(getenv func(string) string) (Config, error) {
	var c Config
	if path := getenv(prefix + "CONFIG"); path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return c, err
		}
		dec := yaml.NewDecoder(strings.NewReader(string(b)))
		dec.KnownFields(true)
		if err := dec.Decode(&c); err != nil {
			return c, fmt.Errorf("%s: %w", path, err)
		}
	}
	var errs []error
	str := func(dst *string, name string) {
		if v := getenv(prefix + name); v != "" {
			*dst = v
		}
	}
	secret := func(dst *string, name string) {
		str(dst, name)
		if path := getenv(prefix + name + "_FILE"); path != "" {
			b, err := os.ReadFile(path)
			if err != nil {
				errs = append(errs, err)
				return
			}
			*dst = strings.TrimRight(string(b), "\r\n")
		}
	}
	list := func(dst *[]string, name string) {
		if v := getenv(prefix + name); v != "" {
			*dst = strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' })
		}
	}
	dur := func(dst *time.Duration, name string) {
		if v := getenv(prefix + name); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s%s: %w", prefix, name, err))
			}
			*dst = d
		}
	}
	str(&c.Listen, "LISTEN")
	str(&c.BaseURL, "BASE_URL")
	str(&c.Bucket, "BUCKET")
	str(&c.Region, "REGION")
	secret(&c.DatabaseURL, "DATABASE_URL")
	secret(&c.DatabasePassword, "DATABASE_PASSWORD")
	str(&c.QueueURL, "QUEUE_URL")
	if v := getenv(prefix + "DATABASE_IAM_AUTH"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%sDATABASE_IAM_AUTH: %w", prefix, err))
		}
		c.DatabaseIAMAuth = b
	}
	if v := getenv(prefix + "OIDC_IDP_LOGOUT"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%sOIDC_IDP_LOGOUT: %w", prefix, err))
		}
		c.OIDC.IdPLogout = b
	}
	if v := getenv(prefix + "DISCOVER_QUEUE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%sDISCOVER_QUEUE: %w", prefix, err))
		}
		c.DiscoverQueue = &b
	}
	dur(&c.PullInterval, "PULL_INTERVAL")
	dur(&c.ResyncInterval, "RESYNC_INTERVAL")
	str(&c.OIDC.Issuer, "OIDC_ISSUER")
	str(&c.OIDC.ClientID, "OIDC_CLIENT_ID")
	secret(&c.OIDC.ClientSecret, "OIDC_CLIENT_SECRET")
	list(&c.OIDC.Scopes, "OIDC_SCOPES")
	str(&c.OIDC.GroupsClaim, "OIDC_GROUPS_CLAIM")
	list(&c.GlobalIdPGroups, "GLOBAL_IDP_GROUPS")
	secret(&c.SessionSecret, "SESSION_SECRET")
	dur(&c.SessionTTL, "SESSION_TTL")
	dur(&c.GroupRefresh, "GROUP_REFRESH")
	list(&c.DevIdPGroups, "DEV_IDP_GROUPS")
	str(&c.AuditRetentionSpec, "AUDIT_RETENTION")
	list(&c.TrustedProxies, "TRUSTED_PROXIES")
	var names string
	secret(&names, "ACCOUNT_NAMES")
	if names != "" {
		m, err := ParseAccountNames(names)
		if err != nil {
			errs = append(errs, fmt.Errorf("%sACCOUNT_NAMES: %w", prefix, err))
		}
		c.AccountNames = m
	}
	if c.AuditRetentionSpec == "" {
		c.AuditRetentionSpec = "365d"
	}
	if d, err := ParseRetention(c.AuditRetentionSpec); err != nil {
		errs = append(errs, fmt.Errorf("%sAUDIT_RETENTION: %w", prefix, err))
	} else {
		c.AuditRetention = d
	}
	for _, s := range c.TrustedProxies {
		pr, err := ParseProxy(s)
		if err != nil {
			errs = append(errs, fmt.Errorf("%sTRUSTED_PROXIES: %w", prefix, err))
			continue
		}
		c.Proxies = append(c.Proxies, pr)
	}
	if err := errors.Join(errs...); err != nil {
		return c, err
	}
	c.defaults()
	return c, c.Check()
}

func (c *Config) defaults() {
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.DiscoverQueue == nil {
		t := true
		c.DiscoverQueue = &t
	}
	if c.PullInterval == 0 {
		c.PullInterval = 5 * time.Minute
	}
	if c.ResyncInterval == 0 {
		c.ResyncInterval = time.Hour
	}
	if c.SessionTTL == 0 {
		c.SessionTTL = 8 * time.Hour
	}
	if c.GroupRefresh == 0 {
		c.GroupRefresh = 15 * time.Minute
	}
}

// Check reports what's missing or wrong, all at once.
func (c Config) Check() error {
	var errs []error
	need := func(v, name string) {
		if v == "" {
			errs = append(errs, fmt.Errorf("%s%s is required", prefix, name))
		}
	}
	need(c.Bucket, "BUCKET")
	need(c.DatabaseURL, "DATABASE_URL")
	need(c.BaseURL, "BASE_URL")
	need(c.SessionSecret, "SESSION_SECRET")
	if len(c.DevIdPGroups) == 0 {
		need(c.OIDC.Issuer, "OIDC_ISSUER")
		need(c.OIDC.ClientID, "OIDC_CLIENT_ID")
		if len(c.GlobalIdPGroups) == 0 {
			errs = append(errs, fmt.Errorf("%sGLOBAL_IDP_GROUPS is required: the IdP groups of the global admins", prefix))
		}
	} else {
		host, _, err := net.SplitHostPort(c.Listen)
		if err != nil || host == "" || !loopback(host) {
			errs = append(errs, fmt.Errorf("%sDEV_IDP_GROUPS signs in anyone who reaches the app: listen on 127.0.0.1 or localhost only (%sLISTEN=127.0.0.1:8080)", prefix, prefix))
		}
	}
	if c.OIDC.IdPLogout && len(c.DevIdPGroups) > 0 {
		errs = append(errs, fmt.Errorf("%sOIDC_IDP_LOGOUT needs an identity provider, not the dev sign-in", prefix))
	}
	if c.SessionSecret != "" && len(c.SessionSecret) < 32 {
		errs = append(errs, fmt.Errorf("%sSESSION_SECRET: at least 32 bytes (openssl rand -base64 48)", prefix))
	}
	for id, name := range c.AccountNames {
		if !accountRE.MatchString(id) || strings.TrimSpace(name) == "" {
			errs = append(errs, fmt.Errorf("account_names: %q=%q: want a 12-digit account ID and a name", id, name))
		}
	}
	if c.DatabaseIAMAuth {
		if err := checkIAMURL(c.DatabaseURL, c.DatabasePassword); err != nil {
			errs = append(errs, fmt.Errorf("%sDATABASE_IAM_AUTH: %w", prefix, err))
		}
	}
	if c.AuditRetention != 0 && c.AuditRetention < 24*time.Hour {
		errs = append(errs, fmt.Errorf("%sAUDIT_RETENTION: at least 1d, or 0 to keep sign-ins forever", prefix))
	}
	if c.GroupRefresh < time.Minute {
		errs = append(errs, fmt.Errorf("%sGROUP_REFRESH: at least 1m", prefix))
	}
	if c.PullInterval < 30*time.Second {
		errs = append(errs, fmt.Errorf("%sPULL_INTERVAL: at least 30s", prefix))
	}
	if c.ResyncInterval < 5*time.Minute {
		errs = append(errs, fmt.Errorf("%sRESYNC_INTERVAL: at least 5m", prefix))
	}
	if c.QueueURL != "" {
		if u, err := url.Parse(c.QueueURL); err != nil || u.Scheme != "https" || u.Host == "" {
			errs = append(errs, fmt.Errorf("%sQUEUE_URL: want https://sqs.<region>.amazonaws.com/<account>/<name>", prefix))
		}
	}
	return errors.Join(errs...)
}

// checkIAMURL checks a database URL for IAM authentication: postgres, a user, no password, TLS.
func checkIAMURL(raw, password string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return errors.New("only for a postgres:// URL (PostgreSQL on RDS or Aurora)")
	}
	if _, has := u.User.Password(); has || password != "" {
		return errors.New("the database password comes from IAM: remove it from the URL and DATABASE_PASSWORD")
	}
	if u.User.Username() == "" {
		return errors.New("name the database user in the URL: postgres://fleet_app@host:5432/fleet?sslmode=verify-full")
	}
	switch u.Query().Get("sslmode") {
	case "require", "verify-ca", "verify-full":
	default:
		return errors.New("RDS needs TLS for IAM authentication: add sslmode=require (or verify-full) to the URL")
	}
	return nil
}

var accountRE = regexp.MustCompile(`^\d{12}$`)

// ParseAccountNames reads account=name pairs, separated by commas or new lines; blank lines and
// lines starting with # are skipped. Names can't hold commas.
func ParseAccountNames(s string) (map[string]string, error) {
	out := map[string]string{}
	for _, item := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' }) {
		item = strings.TrimSpace(item)
		if item == "" || strings.HasPrefix(item, "#") {
			continue
		}
		id, name, ok := strings.Cut(item, "=")
		id, name = strings.TrimSpace(id), strings.TrimSpace(name)
		if !ok || !accountRE.MatchString(id) || name == "" {
			return nil, fmt.Errorf("%q: want <12-digit account ID>=<name>", item)
		}
		out[id] = name
	}
	return out, nil
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ParseRetention reads a retention: whole days ("365d"), a Go duration ("720h"), or "0" for
// forever.
func ParseRetention(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "0" {
		return 0, nil
	}
	if d, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(d)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("%q: want days such as 365d, a duration such as 720h, or 0", s)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%q: want days such as 365d, a duration such as 720h, or 0", s)
	}
	return d, nil
}

// ParseProxy reads a trusted proxy: a CIDR (10.0.0.0/16) or a single address.
func ParseProxy(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return p, fmt.Errorf("%q: not a CIDR", s)
		}
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%q: not an address or CIDR", s)
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}
