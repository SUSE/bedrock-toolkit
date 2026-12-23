package awsx

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"syscall"
	"testing"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestErrorReason(t *testing.T) {
	wrapSDK := func(err error) error {
		return &smithy.OperationError{
			ServiceID:     "Bedrock",
			OperationName: "GetAccountDataRetention",
			Err:           &smithyhttp.RequestSendError{Err: err},
		}
	}
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"api error", &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded"}, "ThrottlingException"},
		{"deadline exceeded", wrapSDK(&url.Error{Op: "Get", URL: "https://bedrock.me-south-1.amazonaws.com", Err: context.DeadlineExceeded}), "timed out"},
		{"net timeout", wrapSDK(&url.Error{Op: "Get", URL: "https://bedrock.me-south-1.amazonaws.com", Err: &net.OpError{Op: "dial", Net: "tcp", Err: timeoutError{}}}), "timed out"},
		{"dns timeout", wrapSDK(&net.DNSError{Err: "i/o timeout", Name: "bedrock.me-south-1.amazonaws.com", IsTimeout: true}), "timed out"},
		{"canceled", wrapSDK(context.Canceled), "canceled"},
		{"dns not found", wrapSDK(&net.DNSError{Err: "no such host", Name: "bedrock.xx-1.amazonaws.com", IsNotFound: true}), "endpoint unreachable: no such host"},
		{"conn refused", wrapSDK(&url.Error{Op: "Get", URL: "https://bedrock.me-south-1.amazonaws.com", Err: &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}}}), "endpoint unreachable: connection refused"},
		{"url error", wrapSDK(&url.Error{Op: "Get", URL: "https://bedrock.me-south-1.amazonaws.com", Err: errors.New("tls: handshake failure")}), "endpoint unreachable: tls: handshake failure"},
		{"http response error", &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: 503}}, Err: errors.New("bad gateway")}}, "HTTP 503"},
		{"wrapped plain error", wrapSDK(errors.New("custom\nfailure")), "custom failure"},
		{"empty error", errors.New(""), "unknown error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ErrorReason(tc.err); got != tc.want {
				t.Errorf("ErrorReason() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRetryerRetriesDNSNotFound(t *testing.T) {
	r := newRetryer()
	if r.MaxAttempts() != RetryMaxAttempts {
		t.Errorf("max attempts %d, want %d", r.MaxAttempts(), RetryMaxAttempts)
	}
	nx := fmt.Errorf("request send failed: %w", &net.OpError{Op: "dial", Net: "tcp",
		Err: &net.DNSError{Err: "no such host", Name: "b.s3.amazonaws.com", IsNotFound: true}})
	if !r.IsErrorRetryable(nx) {
		t.Error("a DNS no-such-host error must be retried")
	}
	if r.IsErrorRetryable(errors.New("access denied")) {
		t.Error("a plain error must not be retried")
	}
}

func TestIsEmptyAccessDenied(t *testing.T) {
	httpWrap := func(status int, err error) error {
		return &awshttp.ResponseError{
			ResponseError: &smithyhttp.ResponseError{
				Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
				Err:      err,
			},
		}
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"bare empty access denied", &smithy.GenericAPIError{Code: "AccessDeniedException", Message: ""}, true},
		{"whitespace message", &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "  \t "}, true},
		{"403 empty access denied", httpWrap(403, &smithy.GenericAPIError{Code: "AccessDeniedException", Message: ""}), true},
		{"403 with message", httpWrap(403, &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "You don't have access to the model."}), false},
		{"400 empty access denied", httpWrap(400, &smithy.GenericAPIError{Code: "AccessDeniedException", Message: ""}), false},
		{"validation error", httpWrap(400, &smithy.GenericAPIError{Code: "ValidationException", Message: ""}), false},
		{"plain error", errors.New("timeout"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsEmptyAccessDenied(tc.err); got != tc.want {
				t.Errorf("IsEmptyAccessDenied() = %v, want %v", got, tc.want)
			}
		})
	}
}
