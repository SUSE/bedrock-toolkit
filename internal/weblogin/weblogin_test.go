package weblogin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

var (
	testCreds = aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}
	testNow   = time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
)

func TestSignGolden(t *testing.T) {
	req, err := Sign(context.Background(), testCreds, "us-west-2", "https://fleet.example.com", "0123456789abcdef0123", testNow)
	if err != nil {
		t.Fatal(err)
	}
	if req.URL != "https://sts.us-west-2.amazonaws.com/" || req.Body != GetCallerIdentityBody {
		t.Fatalf("url %q body %q", req.URL, req.Body)
	}
	want := map[string]string{
		"Host":                   "sts.us-west-2.amazonaws.com",
		"X-Amz-Date":             "20261103T100000Z",
		"Content-Type":           "application/x-www-form-urlencoded; charset=utf-8",
		"X-Bedrock-Fleet-Server": "https://fleet.example.com",
		"X-Bedrock-Fleet-Nonce":  "0123456789abcdef0123",
		"Authorization": "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20261103/us-west-2/sts/aws4_request, " +
			"SignedHeaders=content-length;content-type;host;x-amz-date;x-bedrock-fleet-nonce;x-bedrock-fleet-server, " +
			"Signature=750b60ae2fd7d1f4fe7ba5be8f5d96b17e366207deae26a98538e41097418811",
	}
	for k, v := range want {
		got := strings.Join(req.Headers[k], ",")
		if got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if global, _ := Sign(context.Background(), testCreds, "", "https://fleet.example.com", "n", testNow); global.URL != "https://sts.us-east-1.amazonaws.com/" {
		t.Errorf("no region: %q", global.URL)
	}
}

func TestOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"https://Fleet.example.com/dash?x=1": "https://fleet.example.com",
		"http://localhost:8088":              "http://localhost:8088",
		"http://127.0.0.1:9000/":             "http://127.0.0.1:9000",
	} {
		if got, err := Origin(in); err != nil || got != want {
			t.Errorf("Origin(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "fleet.example.com", "http://fleet.example.com", "ftp://x", "https://u:p@fleet.example.com"} {
		if _, err := Origin(in); err == nil {
			t.Errorf("Origin(%q) passed", in)
		}
	}
}

func fakeApp(t *testing.T, answer func(origin string, req LoginRequest) (int, any)) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != Path {
			http.NotFound(w, r)
			return
		}
		var req LoginRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("body: %v", err)
		}
		code, body := answer(srv.URL, req)
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func cfg() aws.Config {
	return aws.Config{Region: "eu-west-1", Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", "")}
}

func TestLogin(t *testing.T) {
	srv := fakeApp(t, func(origin string, req LoginRequest) (int, any) {
		if req.Headers[ServerHeader][0] != origin || len(req.Headers[NonceHeader][0]) < 16 {
			t.Errorf("headers %v", req.Headers)
		}
		return 200, LoginResponse{ARN: "arn:aws:sts::111122223333:assumed-role/admin/achen@example.com", Roles: "global", URL: origin + "/login/aws?code=c"}
	})
	res, err := Client{}.Login(context.Background(), cfg(), srv.URL)
	if err != nil || res.Roles != "global" {
		t.Fatalf("%+v %v", res, err)
	}

	refused := fakeApp(t, func(string, LoginRequest) (int, any) {
		return 403, map[string]string{"error": "signed for another app"}
	})
	if _, err := (Client{}).Login(context.Background(), cfg(), refused.URL); err == nil || !strings.Contains(err.Error(), "signed for another app") {
		t.Errorf("refused: %v", err)
	}
	elsewhere := fakeApp(t, func(string, LoginRequest) (int, any) {
		return 200, LoginResponse{ARN: "arn", URL: "https://evil.example.com/login/aws?code=c"}
	})
	if _, err := (Client{}).Login(context.Background(), cfg(), elsewhere.URL); err == nil || !strings.Contains(err.Error(), "another site") {
		t.Errorf("elsewhere: %v", err)
	}
	if _, err := (Client{}).Login(context.Background(), aws.Config{}, srv.URL); err == nil {
		t.Error("no credentials passed")
	}
}

func TestCommand(t *testing.T) {
	srv := fakeApp(t, func(origin string, _ LoginRequest) (int, any) {
		return 200, LoginResponse{ARN: "arn:aws:sts::111122223333:assumed-role/r/s", URL: origin + "/login/aws?code=c"}
	})
	var opened, profile string
	c := &Command{
		Load:    func(_ context.Context, p string) (aws.Config, error) { profile = p; return cfg(), nil },
		Open:    func(u string) error { opened = u; return nil },
		Profile: func() string { return "admin" },
		Getenv:  func(k string) string { return map[string]string{URLEnv: srv.URL}[k] },
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		cmd := c.Cobra(&out, nil)
		cmd.SetArgs(args)
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		err := cmd.Execute()
		return out.String(), err
	}
	out, err := run("login")
	if err != nil || profile != "admin" || opened != srv.URL+"/login/aws?code=c" || !strings.Contains(out, "Signed in as arn:aws:sts::111122223333:assumed-role/r/s") {
		t.Fatalf("env URL: %q %v profile %q opened %q", out, err, profile, opened)
	}
	opened = ""
	out, err = run("login", srv.URL, "--no-browser")
	if err != nil || opened != "" || !strings.Contains(out, srv.URL+"/login/aws?code=c") {
		t.Fatalf("--no-browser: %q %v", out, err)
	}
	c.Getenv = func(string) string { return "" }
	if _, err := run("login"); err == nil || !strings.Contains(err.Error(), URLEnv) {
		t.Errorf("no URL: %v", err)
	}
}

func TestViewCheckAndLoginView(t *testing.T) {
	for _, good := range []View{
		{},
		{Kind: ViewSetup, Account: "111122223333", ID: "team-a"},
		{Kind: ViewFleet},
		{Kind: ViewUser},
	} {
		if err := good.Check(); err != nil {
			t.Errorf("Check(%+v) = %v, want nil", good, err)
		}
	}
	for _, bad := range []View{
		{Kind: "bogus"},
		{Kind: "account"},
		{Kind: ViewSetup, Account: "111122223333"},
		{Kind: ViewSetup, ID: "team"},
		{Kind: ViewSetup, Account: "bad", ID: "team"},
		{Kind: ViewSetup, Account: "111122223333", ID: "../x"},
		{Kind: ViewFleet, Account: "111122223333"},
		{Kind: ViewUser, ID: "extra"},
	} {
		if err := bad.Check(); err == nil {
			t.Errorf("Check(%+v) = nil, want error", bad)
		}
	}

	// LoginView sends view as an unsigned JSON field without adding any new signed header,
	// and a legacy decoder (without View) still accepts the payload cleanly.
	var rawBody []byte
	var gotReq LoginRequest
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		rawBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(rawBody, &gotReq); err != nil {
			t.Fatal(err)
		}
		_ = json.NewEncoder(w).Encode(LoginResponse{ARN: "arn:aws:sts::111122223333:assumed-role/admin/a", Roles: "account:111122223333/team", URL: srv.URL + "/login/aws?code=1"})
	}))
	defer srv.Close()

	cfg := aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "")}
	c := &Client{HTTP: srv.Client()}
	wantView := &View{Kind: ViewSetup, Account: "111122223333", ID: "team"}
	if _, err := c.LoginView(context.Background(), cfg, srv.URL, wantView); err != nil {
		t.Fatalf("LoginView: %v", err)
	}
	if gotReq.View == nil || *gotReq.View != *wantView {
		t.Fatalf("View = %+v, want %+v", gotReq.View, wantView)
	}
	// Verify signed headers contain only the existing STS headers (no view header).
	authz := http.Header(gotReq.Headers).Get("Authorization")
	if strings.Contains(strings.ToLower(authz), "view") {
		t.Fatalf("view leaked into Authorization signed headers: %s", authz)
	}
	// Verify a legacy decoder (only url, headers, body) accepts the new JSON.
	type legacyLoginRequest struct {
		URL     string              `json:"url"`
		Headers map[string][]string `json:"headers"`
		Body    string              `json:"body"`
	}
	var legacy legacyLoginRequest
	if err := json.Unmarshal(rawBody, &legacy); err != nil || legacy.URL == "" || legacy.Body == "" {
		t.Fatalf("legacy decoder failed: err=%v req=%+v", err, legacy)
	}
}
