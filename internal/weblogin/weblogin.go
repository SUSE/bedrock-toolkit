// Package weblogin signs a person in to the fleet web app (bedrock-fleet-web) with their AWS
// identity. It is shared by `bedrock web login`, `bedrock-admin web login`, and
// `bedrock-fleet web login`.
//
// The CLI signs an sts:GetCallerIdentity request with the person's AWS credentials, but doesn't
// send it to STS: it posts it to the app, which checks it, sends it to STS and learns who signed
// it. The signature covers the app's origin and a random nonce, so it is good only for this app,
// once and for a few minutes, and only to ask STS who signed it. The credentials never leave the
// computer. The app answers with a one-time link that the browser opens to finish signing in.
package weblogin

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/SUSE/bedrock-toolkit/internal/config"
)

// Headers of a sign-in request. Both are signed: the server header ties the signature to one app,
// the nonce makes it single use.
const (
	ServerHeader = "X-Bedrock-Fleet-Server"
	NonceHeader  = "X-Bedrock-Fleet-Nonce"
)

// GetCallerIdentityBody is the only request body the app sends to STS.
const GetCallerIdentityBody = "Action=GetCallerIdentity&Version=2011-06-15"

// contentType is the signed request's Content-Type.
const contentType = "application/x-www-form-urlencoded; charset=utf-8"

// Path is where the app takes sign-in requests.
const Path = "/api/login/aws"

// URLEnv names the app's URL when the command gets none.
const URLEnv = "BEDROCK_FLEET_URL"

// View kinds sent by each CLI in LoginRequest.View to narrow the web app session to the view
// matching that CLI's role. An empty Kind (old CLIs) keeps the full access the role allows.
const (
	ViewSetup = "setup"
	ViewFleet = "fleet"
	ViewUser  = "user"
)

// View narrows a sign-in session to the view of the CLI that requested it. It is intentionally
// unsigned (not part of the SigV4 headers): old apps ignore the JSON field, and new apps only
// intersect it with what the caller is already allowed, never widen access.
type View struct {
	Kind    string `json:"kind,omitempty"`
	Account string `json:"account,omitempty"`
	ID      string `json:"id,omitempty"`
}

// Empty reports whether no view narrowing was requested (e.g. an older CLI).
func (v View) Empty() bool { return v.Kind == "" }

// String formats a non-empty View for logs and audit records.
func (v View) String() string {
	switch v.Kind {
	case ViewSetup:
		if v.Account != "" && v.ID != "" {
			return "setup:" + v.Account + "/" + v.ID
		}
		return "setup"
	default:
		return v.Kind
	}
}

var accountRe = regexp.MustCompile(`^\d{12}$`)

// Check validates a View from a login request. An empty View is valid.
func (v View) Check() error {
	switch v.Kind {
	case "":
		if v.Account != "" || v.ID != "" {
			return errors.New("view: account and id require kind")
		}
		return nil
	case ViewSetup:
		if !accountRe.MatchString(v.Account) {
			return fmt.Errorf("view: setup view requires a 12-digit account ID, got %q", v.Account)
		}
		if !config.ValidID(v.ID) {
			return fmt.Errorf("view: setup view requires a valid setup ID, got %q", v.ID)
		}
		return nil
	case ViewFleet, ViewUser:
		if v.Account != "" || v.ID != "" {
			return fmt.Errorf("view: %s view does not accept account or setup ID", v.Kind)
		}
		return nil
	default:
		return fmt.Errorf("view: unknown kind %q", v.Kind)
	}
}

// LoginRequest is the body of POST /api/login/aws: a signed, unsent sts:GetCallerIdentity request,
// with an optional unsigned View that narrows the session to the requesting CLI's role.
type LoginRequest struct {
	URL     string              `json:"url"`
	Headers map[string][]string `json:"headers"`
	Body    string              `json:"body"`
	View    *View               `json:"view,omitempty"`
}

// LoginResponse answers it: who signed the request, what they may see, and where the browser
// goes to finish signing in.
type LoginResponse struct {
	ARN   string `json:"arn"`
	Roles string `json:"roles,omitempty"`
	URL   string `json:"url"`
}

// Origin is the app's origin (scheme://host[:port]) from its URL. It must be https, except on
// this computer.
func Origin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", fmt.Errorf("%q: want the app's URL, such as https://fleet.example.com", raw)
	}
	if u.Scheme == "http" && !loopback(u.Hostname()) {
		return "", fmt.Errorf("%q: the app's URL must be https (http only on localhost)", raw)
	}
	return strings.ToLower(u.Scheme + "://" + u.Host), nil
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Endpoint is the STS endpoint of region (the global one without a region).
func Endpoint(region string) string {
	if region == "" {
		return "https://sts.amazonaws.com/"
	}
	return "https://sts." + region + ".amazonaws.com/"
}

// Sign signs an unsent sts:GetCallerIdentity request for origin with creds, at now, for the STS
// endpoint of region (us-east-1 for "").
func Sign(ctx context.Context, creds aws.Credentials, region, origin, nonce string, now time.Time) (LoginRequest, error) {
	if region == "" {
		region = "us-east-1"
	}
	endpoint := Endpoint(region)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(GetCallerIdentityBody))
	if err != nil {
		return LoginRequest{}, err
	}
	r.Header.Set("Content-Type", contentType)
	r.Header.Set(ServerHeader, origin)
	r.Header.Set(NonceHeader, nonce)
	sum := sha256.Sum256([]byte(GetCallerIdentityBody))
	if err := v4.NewSigner().SignHTTP(ctx, creds, r, hex.EncodeToString(sum[:]), "sts", region, now.UTC()); err != nil {
		return LoginRequest{}, fmt.Errorf("signing the sign-in request: %w", err)
	}
	h := map[string][]string{"Host": {r.Host}}
	for k, v := range r.Header {
		h[k] = v
	}
	return LoginRequest{URL: endpoint, Headers: h, Body: GetCallerIdentityBody}, nil
}

// Nonce is a random sign-in nonce.
func Nonce() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Client signs in to an app.
type Client struct {
	HTTP *http.Client
	Now  func() time.Time
}

// Login signs a request with cfg's credentials and region and sends it to the app at origin. The
// response's URL is checked to be the app's.
func (c Client) Login(ctx context.Context, cfg aws.Config, origin string) (LoginResponse, error) {
	return c.LoginView(ctx, cfg, origin, nil)
}

// LoginView is Login with an optional unsigned View to narrow the web app session.
func (c Client) LoginView(ctx context.Context, cfg aws.Config, origin string, view *View) (LoginResponse, error) {
	if cfg.Credentials == nil {
		return LoginResponse{}, errors.New("no AWS credentials: pass --profile or sign in to AWS first")
	}
	creds, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return LoginResponse{}, fmt.Errorf("reading your AWS credentials: %w", err)
	}
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	req, err := Sign(ctx, creds, cfg.Region, origin, Nonce(), now)
	if err != nil {
		return LoginResponse{}, err
	}
	if view != nil && !view.Empty() {
		v := *view
		req.View = &v
	}
	body, _ := json.Marshal(req)
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+Path, bytes.NewReader(body))
	if err != nil {
		return LoginResponse{}, err
	}
	r.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(r)
	if err != nil {
		return LoginResponse{}, fmt.Errorf("reaching %s: %w", origin, err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			return LoginResponse{}, fmt.Errorf("%s refused the sign-in: %s", origin, e.Error)
		}
		return LoginResponse{}, fmt.Errorf("%s refused the sign-in: %s", origin, res.Status)
	}
	var out LoginResponse
	if err := json.Unmarshal(b, &out); err != nil || out.ARN == "" {
		return LoginResponse{}, fmt.Errorf("%s: unreadable answer; is this the fleet web app?", origin)
	}
	if !strings.HasPrefix(out.URL, origin+"/") {
		return LoginResponse{}, fmt.Errorf("%s answered with a link to another site: %q", origin, out.URL)
	}
	return out, nil
}
