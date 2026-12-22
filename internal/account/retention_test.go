package account

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/bedrock"
	btypes "github.com/aws/aws-sdk-go-v2/service/bedrock/types"
	"github.com/aws/smithy-go"

	"github.com/SUSE/bedrock-toolkit/internal/plan"
)

func TestPlanRetention(t *testing.T) {
	modes := []regionMode{
		{region: "us-east-1", mode: "none"},
		{region: "us-east-2", mode: "inherit"},
		{region: "us-west-2", mode: ""},
		{region: "eu-west-1", mode: "aws_review"},
		{region: "me-south-1", noBedrock: true},
		{region: "ap-south-2", denied: true},
	}
	p := planRetention(modes, false)
	if !slices.Equal(p.set, []string{"us-east-2", "us-west-2"}) || p.none != 1 ||
		!slices.Equal(p.conflicts, []string{"eu-west-1 (aws_review)"}) || !slices.Equal(p.unread, []string{"ap-south-2 (access denied)"}) {
		t.Fatalf("default: %+v", p)
	}
	// A listed region without Bedrock is a warning; a chosen mode stays a conflict.
	p = planRetention(modes, true)
	if !slices.Equal(p.conflicts, []string{"eu-west-1 (aws_review)"}) ||
		!slices.Equal(p.unread, []string{"me-south-1 (no Bedrock there)", "ap-south-2 (access denied)"}) {
		t.Fatalf("listed: %+v", p)
	}

	// Non-API transport errors produce a short readable reason rather than empty "()".
	timeout := &smithy.OperationError{
		ServiceID:     "Bedrock",
		OperationName: "GetAccountDataRetention",
		Err:           &url.Error{Op: "Get", URL: "https://bedrock.me-south-1.amazonaws.com", Err: context.DeadlineExceeded},
	}
	refused := &url.Error{
		Op:  "Get",
		URL: "https://bedrock.af-south-1.amazonaws.com",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}},
	}
	throttled := &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded"}
	p = planRetention([]regionMode{
		{region: "me-south-1", err: timeout},
		{region: "af-south-1", err: refused},
		{region: "ap-east-1", err: throttled},
	}, false)
	wantUnread := []string{
		"me-south-1 (timed out)",
		"af-south-1 (endpoint unreachable: connection refused)",
		"ap-east-1 (ThrottlingException)",
	}
	if !slices.Equal(p.unread, wantUnread) {
		t.Fatalf("transport/api errors: got %v, want %v", p.unread, wantUnread)
	}
	it := &plan.Item{Op: plan.OK}
	p.fill(it, nil)
	wantWarn := "can't read or set the data retention mode in me-south-1 (timed out)"
	if len(it.Warnings) != 3 || it.Warnings[0] != wantWarn {
		t.Fatalf("warnings: got %v, want first %q", it.Warnings, wantWarn)
	}
}

func TestRetentionItem(t *testing.T) {
	var put []string
	putter := func(_ context.Context, regions []string) error { put = regions; return nil }

	it := &plan.Item{Op: plan.OK}
	retentionPlan{conflicts: []string{"eu-west-1 (aws_review)"}, set: []string{"us-east-2"}}.fill(it, putter)
	if it.Op != plan.Conflict || !strings.Contains(it.Status, "set to another mode on purpose in eu-west-1 (aws_review)") ||
		!strings.Contains(it.Status, "put-account-data-retention --mode none") || !strings.Contains(it.Status, "data_retention.regions") ||
		strings.Contains(it.Status, "unmanaged") || it.Apply != nil {
		t.Fatalf("conflict: %+v", it)
	}

	it = &plan.Item{Op: plan.OK}
	retentionPlan{set: []string{"us-east-2", "eu-west-1"}, unread: []string{"ap-south-2 (access denied)"}}.fill(it, putter)
	if it.Op != plan.Update || !slices.Equal(it.Details, []string{"set none in us-east-2, eu-west-1"}) ||
		len(it.Warnings) != 1 || !strings.Contains(it.Warnings[0], "ap-south-2 (access denied)") {
		t.Fatalf("update: %+v", it)
	}
	if err := it.Apply(context.Background()); err != nil || !slices.Equal(put, []string{"us-east-2", "eu-west-1"}) {
		t.Fatalf("apply: %v %v", err, put)
	}

	it = &plan.Item{Op: plan.OK}
	retentionPlan{none: 17}.fill(it, putter)
	if it.Op != plan.OK || it.Status != "none in 17 regions" {
		t.Fatalf("ok: %+v", it)
	}
}

type fakeRetention struct {
	mode btypes.DataRetentionMode
	err  error
}

func (f fakeRetention) GetAccountDataRetention(context.Context, *bedrock.GetAccountDataRetentionInput, ...func(*bedrock.Options)) (*bedrock.GetAccountDataRetentionOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &bedrock.GetAccountDataRetentionOutput{Mode: f.mode}, nil
}

func (f fakeRetention) PutAccountDataRetention(context.Context, *bedrock.PutAccountDataRetentionInput, ...func(*bedrock.Options)) (*bedrock.PutAccountDataRetentionOutput, error) {
	return &bedrock.PutAccountDataRetentionOutput{}, nil
}

func TestReadMode(t *testing.T) {
	ctx := context.Background()
	if m := readMode(ctx, fakeRetention{mode: btypes.DataRetentionModeInherit}, "us-east-1"); m.mode != "inherit" || m.err != nil {
		t.Fatalf("inherit: %+v", m)
	}
	dns := &net.DNSError{Err: "no such host", Name: "bedrock.xx-1.amazonaws.com", IsNotFound: true}
	if m := readMode(ctx, fakeRetention{err: dns}, "xx-1"); !m.noBedrock {
		t.Fatalf("no endpoint: %+v", m)
	}
	denied := &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "explicit deny in a service control policy"}
	if m := readMode(ctx, fakeRetention{err: denied}, "us-east-1"); !m.denied {
		t.Fatalf("denied: %+v", m)
	}
	if m := readMode(ctx, fakeRetention{err: errors.New("boom")}, "us-east-1"); m.err == nil {
		t.Fatalf("other: %+v", m)
	}
}
