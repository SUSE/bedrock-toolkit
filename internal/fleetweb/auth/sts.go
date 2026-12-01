package auth

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
)

// Headers of a sign-in request. Both must be signed: the server header ties the signature to this
// app, so another app the person signs in to can't replay it here, and the nonce makes it single use.
const (
	ServerHeader = weblogin.ServerHeader
	NonceHeader  = weblogin.NonceHeader
)

// GetCallerIdentityBody is the only request body the app sends to STS.
const GetCallerIdentityBody = weblogin.GetCallerIdentityBody

// DefaultRegions are the regions whose STS endpoints sign-in requests may use, besides the global
// sts.amazonaws.com.
var DefaultRegions = []string{
	"af-south-1", "ap-east-1", "ap-east-2", "ap-northeast-1", "ap-northeast-2", "ap-northeast-3",
	"ap-south-1", "ap-south-2", "ap-southeast-1", "ap-southeast-2", "ap-southeast-3", "ap-southeast-4",
	"ap-southeast-5", "ap-southeast-7", "ca-central-1", "ca-west-1", "eu-central-1", "eu-central-2",
	"eu-north-1", "eu-south-1", "eu-south-2", "eu-west-1", "eu-west-2", "eu-west-3", "il-central-1",
	"me-central-1", "me-south-1", "mx-central-1", "sa-east-1", "us-east-1", "us-east-2",
	"us-gov-east-1", "us-gov-west-1", "us-west-1", "us-west-2",
}

// Verifier checks a signed sts:GetCallerIdentity request and sends it to STS.
type Verifier struct {
	// Regions are the allowed regional STS endpoints (default DefaultRegions).
	Regions []string
	// Endpoint, for tests only, receives the requests instead of the signed STS endpoint.
	Endpoint string
	Nonces   interface {
		UseNonce(ctx context.Context, nonce string, expires time.Time) (bool, error)
	}
	Client *http.Client
	// MaxSkew is how far the signing time may be from now (default 5 minutes).
	MaxSkew time.Duration
	Now     func() time.Time
}

// Identity is who signed a request, as STS says.
type Identity struct {
	ARN     string
	Account string
	UserID  string
}

// VerifyError is a refused sign-in request; Msg is for the person.
type VerifyError struct {
	Code int
	Msg  string
}

func (e *VerifyError) Error() string { return e.Msg }

func refuse(code int, format string, args ...any) error {
	return &VerifyError{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// forwarded are the headers sent on to STS; any others are dropped.
var forwarded = []string{"Authorization", "Content-Type", "X-Amz-Date", "X-Amz-Security-Token",
	"X-Amz-Content-Sha256", ServerHeader, NonceHeader}

// Verify checks req is a fresh sts:GetCallerIdentity request signed for server (the app's origin)
// and for an official STS endpoint, sends it, and returns who signed it. Errors other than
// *VerifyError mean STS couldn't be reached.
func (v *Verifier) Verify(ctx context.Context, server string, req LoginRequest) (Identity, error) {
	now := time.Now()
	if v.Now != nil {
		now = v.Now()
	}
	skew := v.MaxSkew
	if skew <= 0 {
		skew = 5 * time.Minute
	}
	u, err := url.Parse(req.URL)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return Identity{}, refuse(http.StatusBadRequest, "the request must go to https://sts[.<region>].amazonaws.com/")
	}
	region, ok := v.region(u.Host)
	if !ok {
		return Identity{}, refuse(http.StatusBadRequest, "%s is not an allowed STS endpoint", u.Host)
	}
	if q, err := url.ParseQuery(req.Body); err != nil || len(q) != 2 || q.Get("Action") != "GetCallerIdentity" || q.Get("Version") != "2011-06-15" ||
		len(q["Action"]) != 1 || len(q["Version"]) != 1 {
		return Identity{}, refuse(http.StatusBadRequest, "the request must be sts:GetCallerIdentity")
	}
	h := http.Header{}
	for k, vs := range req.Headers {
		k = http.CanonicalHeaderKey(k)
		if len(vs) != 1 {
			return Identity{}, refuse(http.StatusBadRequest, "header %s: want one value", k)
		}
		if k == "Host" && !strings.EqualFold(vs[0], u.Host) {
			return Identity{}, refuse(http.StatusBadRequest, "the Host header isn't the URL's")
		}
		if slices.Contains(forwarded, k) {
			h.Set(k, vs[0])
		}
	}
	if got := h.Get(ServerHeader); got != server {
		return Identity{}, refuse(http.StatusBadRequest, "the request is signed for %q, not this app (%s): pass this app's URL to web login", got, server)
	}
	scope, signed, err := parseAuthorization(h.Get("Authorization"))
	if err != nil {
		return Identity{}, refuse(http.StatusBadRequest, "authorization: %v", err)
	}
	if len(scope) != 5 || scope[2] != region || scope[3] != "sts" || scope[4] != "aws4_request" {
		return Identity{}, refuse(http.StatusBadRequest, "the signature's scope must be %s/sts", region)
	}
	for _, need := range []string{"host", "x-amz-date", strings.ToLower(ServerHeader), strings.ToLower(NonceHeader)} {
		if !slices.Contains(signed, need) {
			return Identity{}, refuse(http.StatusBadRequest, "the signature must cover %s", need)
		}
	}
	at, err := time.Parse("20060102T150405Z", h.Get("X-Amz-Date"))
	if err != nil || at.Format("20060102") != scope[1] {
		return Identity{}, refuse(http.StatusBadRequest, "X-Amz-Date is missing or doesn't match the signature's date")
	}
	if d := now.Sub(at); d > skew || d < -skew {
		return Identity{}, refuse(http.StatusUnauthorized, "the request was signed at %s, more than %s from now: check the clock and run web login again", at.Format(time.RFC3339), skew)
	}
	nonce := h.Get(NonceHeader)
	if len(nonce) < 16 || len(nonce) > 128 {
		return Identity{}, refuse(http.StatusBadRequest, "%s: want 16 to 128 characters", NonceHeader)
	}
	fresh, err := v.Nonces.UseNonce(ctx, nonce, at.Add(2*skew))
	if err != nil {
		return Identity{}, err
	}
	if !fresh {
		return Identity{}, refuse(http.StatusUnauthorized, "this sign-in request was used already: run web login again")
	}
	return v.send(ctx, u, h, req.Body)
}

// region is the signing region of an allowed STS host.
func (v *Verifier) region(host string) (string, bool) {
	host = strings.ToLower(host)
	if host == "sts.amazonaws.com" {
		return "us-east-1", true
	}
	r, ok := strings.CutPrefix(host, "sts.")
	if !ok {
		return "", false
	}
	r, ok = strings.CutSuffix(r, ".amazonaws.com")
	regions := v.Regions
	if regions == nil {
		regions = DefaultRegions
	}
	return r, ok && slices.Contains(regions, r)
}

// parseAuthorization returns the credential scope (key ID, date, region, service, terminator)
// and the signed headers of a SigV4 Authorization header.
func parseAuthorization(s string) (scope, signed []string, err error) {
	rest, ok := strings.CutPrefix(s, "AWS4-HMAC-SHA256 ")
	if !ok {
		return nil, nil, errors.New("want AWS4-HMAC-SHA256")
	}
	for part := range strings.SplitSeq(rest, ",") {
		k, val, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch k {
		case "Credential":
			scope = strings.Split(val, "/")
		case "SignedHeaders":
			signed = strings.Split(val, ";")
		}
	}
	if scope == nil || signed == nil {
		return nil, nil, errors.New("want Credential and SignedHeaders")
	}
	return scope, signed, nil
}

type stsResponse struct {
	Result struct {
		Arn     string `xml:"Arn"`
		UserID  string `xml:"UserId"`
		Account string `xml:"Account"`
	} `xml:"GetCallerIdentityResult"`
}

type stsError struct {
	Error struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	} `xml:"Error"`
}

func (v *Verifier) send(ctx context.Context, u *url.URL, h http.Header, body string) (Identity, error) {
	target := u.String()
	if v.Endpoint != "" {
		target = v.Endpoint
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(body))
	if err != nil {
		return Identity{}, err
	}
	r.Header = h
	r.Host = u.Host
	client := v.Client
	if client == nil {
		client = &http.Client{}
	}
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(r)
	if err != nil {
		return Identity{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return Identity{}, err
	}
	switch {
	case resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests:
		return Identity{}, fmt.Errorf("STS: %s", resp.Status)
	case resp.StatusCode != http.StatusOK:
		var e stsError
		_ = xml.Unmarshal(b, &e)
		return Identity{}, refuse(http.StatusUnauthorized, "AWS STS refused the request: %s", strings.TrimSpace(e.Error.Code+" "+e.Error.Message))
	}
	var out stsResponse
	if err := xml.Unmarshal(b, &out); err != nil || out.Result.Arn == "" {
		return Identity{}, fmt.Errorf("STS: unreadable answer")
	}
	c2, err := fleet.ParseCaller(out.Result.Arn)
	if err != nil {
		return Identity{}, refuse(http.StatusForbidden, "%s can't sign in: %v", out.Result.Arn, err)
	}
	if c2.Account != out.Result.Account {
		return Identity{}, fmt.Errorf("STS: the ARN's account isn't the answer's")
	}
	return Identity{ARN: out.Result.Arn, Account: out.Result.Account, UserID: out.Result.UserID}, nil
}
