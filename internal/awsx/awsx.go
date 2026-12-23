// Package awsx builds the AWS SDK clients the CLIs use.
package awsx

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/account"
	"github.com/aws/aws-sdk-go-v2/service/bcmdataexports"
	"github.com/aws/aws-sdk-go-v2/service/bedrock"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcorecontrol"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/budgets"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/costexplorer"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
)

// Clients holds one client per service, all for the same credentials.
type Clients struct {
	Cfg       aws.Config
	Account   string
	CallerArn string
	Region    string

	IAM       *iam.Client
	STS       *sts.Client
	S3        *s3.Client
	Budgets   *budgets.Client
	Exports   *bcmdataexports.Client
	Lambda    *lambda.Client
	Logs      *cloudwatchlogs.Client
	Scheduler *scheduler.Client
	SNS       *sns.Client
	Bedrock   *bedrock.Client
	Runtime   *bedrockruntime.Client
	CE        *costexplorer.Client
	AgentCore *bedrockagentcorecontrol.Client
	// AccountAPI is the AWS Account API (the account's regions), called in us-east-1.
	AccountAPI *account.Client
}

// RetryMaxAttempts is the SDK's attempts per call. The default 3 isn't enough for AWS Budgets,
// which throttles a plan or the Lambda reading many users' budgets.
const RetryMaxAttempts = 10

// newRetryer is the SDK's standard retryer with RetryMaxAttempts that also retries failed DNS
// lookups. The SDK treats "no such host" as final, but resolvers fail transiently under many
// lookups at once, or for a bucket created seconds ago.
func newRetryer() aws.Retryer {
	return retry.NewStandard(func(o *retry.StandardOptions) {
		o.MaxAttempts = RetryMaxAttempts
		o.Retryables = append([]retry.IsErrorRetryable{retry.IsErrorRetryableFunc(dnsNotFound)}, o.Retryables...)
	})
}

// IsDNSNotFound reports whether err is a failed DNS lookup, such as for a service endpoint a region
// doesn't have.
func IsDNSNotFound(err error) bool { return dnsNotFound(err) == aws.TrueTernary }

// RuntimeIn is a Bedrock runtime client in another region.
func (c *Clients) RuntimeIn(region string) *bedrockruntime.Client {
	cfg := c.Cfg.Copy()
	cfg.Region = region
	return bedrockruntime.NewFromConfig(cfg)
}

// BedrockIn returns a Bedrock control plane client for region that doesn't retry failed DNS
// lookups, to probe regions that may not offer Bedrock.
func (c *Clients) BedrockIn(region string) *bedrock.Client {
	return bedrock.NewFromConfig(c.Cfg, func(o *bedrock.Options) {
		o.Region = region
		o.Retryer = retry.NewStandard()
	})
}

func dnsNotFound(err error) aws.Ternary {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return aws.TrueTernary
	}
	return aws.UnknownTernary
}

// Load reads AWS credentials for profile ("" for the default chain) and region.
func Load(ctx context.Context, profile, region string) (aws.Config, error) {
	// A stalled connection otherwise blocks a call for minutes; with a timeout the SDK retries it.
	httpClient := awshttp.NewBuildableClient().WithTransportOptions(func(t *http.Transport) {
		t.ResponseHeaderTimeout = 60 * time.Second
	})
	opts := []func(*awsconfig.LoadOptions) error{awsconfig.WithHTTPClient(httpClient),
		awsconfig.WithRetryer(newRetryer)}
	if profile != "" {
		opts = append(opts, awsconfig.WithSharedConfigProfile(profile))
	}
	if region != "" {
		opts = append(opts, awsconfig.WithRegion(region))
	}
	return awsconfig.LoadDefaultConfig(ctx, opts...)
}

// New loads credentials and checks who they belong to. When account is not empty, it must match.
func New(ctx context.Context, profile, region, account string) (*Clients, error) {
	cfg, err := Load(ctx, profile, region)
	if err != nil {
		return nil, fmt.Errorf("loading AWS credentials: %w", err)
	}
	c := FromConfig(cfg)
	id, err := c.STS.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		// Opt-in regions that the account hasn't enabled reject every token at their STS endpoint.
		if ErrorCode(err) == "InvalidClientTokenId" && cfg.Region != "" && cfg.Region != "us-east-1" {
			east := cfg.Copy()
			east.Region = "us-east-1"
			if id, e := sts.NewFromConfig(east).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}); e == nil {
				return nil, fmt.Errorf("region %s is not enabled in account %s (an opt-in region): use another region, or enable it in the AWS console under Account, AWS Regions", cfg.Region, aws.ToString(id.Account))
			}
		}
		hint := ""
		if profile != "" {
			hint = fmt.Sprintf(" (try: bedrock-admin login --profile %s)", profile)
		}
		return nil, fmt.Errorf("AWS credentials don't work%s: %w", hint, err)
	}
	c.Account, c.CallerArn = aws.ToString(id.Account), aws.ToString(id.Arn)
	if account != "" && c.Account != account {
		return nil, fmt.Errorf("these credentials are for account %s, but the config is for %s", c.Account, account)
	}
	return c, nil
}

// QuietS3 stops the SDK logging "Response has no supported checksum" for ranged GETs.
func QuietS3(o *s3.Options) { o.DisableLogOutputChecksumValidationSkipped = true }

// FromConfig creates every client. Data Exports and Cost Explorer are always called in us-east-1.
func FromConfig(cfg aws.Config) *Clients {
	east := cfg.Copy()
	east.Region = "us-east-1"
	return &Clients{
		Cfg:        cfg,
		Region:     cfg.Region,
		IAM:        iam.NewFromConfig(cfg),
		STS:        sts.NewFromConfig(cfg),
		S3:         s3.NewFromConfig(cfg, QuietS3),
		Budgets:    budgets.NewFromConfig(cfg),
		Exports:    bcmdataexports.NewFromConfig(east),
		Lambda:     lambda.NewFromConfig(cfg),
		Logs:       cloudwatchlogs.NewFromConfig(cfg),
		Scheduler:  scheduler.NewFromConfig(cfg),
		SNS:        sns.NewFromConfig(cfg),
		Bedrock:    bedrock.NewFromConfig(cfg),
		Runtime:    bedrockruntime.NewFromConfig(cfg),
		CE:         costexplorer.NewFromConfig(east),
		AgentCore:  bedrockagentcorecontrol.NewFromConfig(cfg),
		AccountAPI: account.NewFromConfig(east),
	}
}

// BucketRegion returns the region of bucket and whether it exists.
func (c *Clients) BucketRegion(ctx context.Context, bucket string) (string, bool, error) {
	loc, err := c.S3.GetBucketLocation(ctx, &s3.GetBucketLocationInput{Bucket: aws.String(bucket)})
	if IsNotFound(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	switch region := string(loc.LocationConstraint); region {
	case "":
		return "us-east-1", true, nil
	case "EU":
		return "eu-west-1", true, nil
	default:
		return region, true, nil
	}
}

// S3In returns an S3 client for region.
func (c *Clients) S3In(region string) *s3.Client {
	if region == "" || region == c.Region {
		return c.S3
	}
	return s3.NewFromConfig(c.Cfg, QuietS3, func(o *s3.Options) { o.Region = region })
}

// BucketS3 returns an S3 client for the bucket's region, or the default client when the region
// can't be read.
func (c *Clients) BucketS3(ctx context.Context, bucket string) *s3.Client {
	region, _, err := c.BucketRegion(ctx, bucket)
	if err != nil {
		return c.S3
	}
	return c.S3In(region)
}

// ErrorCode returns the AWS error code of err, or "".
func ErrorCode(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

// ErrorReason returns a short, one-line reason for err: the AWS error code when err is an API
// error, or a readable summary for transport and other non-API failures.
func ErrorReason(err error) string {
	if err == nil {
		return ""
	}
	if code := ErrorCode(err); code != "" {
		return code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timed out"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timed out"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.IsNotFound {
			return "endpoint unreachable: no such host"
		}
		if s := oneLine(dnsErr.Err); s != "" {
			return "endpoint unreachable: " + s
		}
		return "endpoint unreachable"
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		cause := opErr.Err
		var sysErr *os.SyscallError
		if errors.As(cause, &sysErr) {
			cause = sysErr.Err
		}
		if cause != nil {
			if s := oneLine(cause.Error()); s != "" {
				return "endpoint unreachable: " + s
			}
		}
		return "endpoint unreachable"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if urlErr.Err != nil {
			if s := oneLine(urlErr.Err.Error()); s != "" {
				return "endpoint unreachable: " + s
			}
		}
		return "endpoint unreachable"
	}
	var re *awshttp.ResponseError
	if errors.As(err, &re) && re.HTTPStatusCode() != 0 {
		return fmt.Sprintf("HTTP %d", re.HTTPStatusCode())
	}
	inner := err
	for {
		u := errors.Unwrap(inner)
		if u == nil {
			break
		}
		inner = u
	}
	if s := oneLine(inner.Error()); s != "" {
		return s
	}
	return "unknown error"
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	const maxLen = 120
	if len(s) > maxLen {
		return s[:maxLen-3] + "..."
	}
	return s
}

// ErrorMessage returns the AWS error message of err, or "".
func ErrorMessage(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorMessage()
	}
	return ""
}

// IsNotFound reports whether err means the resource does not exist.
func IsNotFound(err error) bool {
	switch ErrorCode(err) {
	case "NoSuchEntity", "NotFoundException", "NoSuchBucket", "NotFound", "ResourceNotFoundException",
		"NoSuchKey", "NoSuchTagSet", "NoSuchBucketPolicy", "NoSuchPublicAccessBlockConfiguration",
		"NoSuchAccessPoint", "NoSuchAccessPointPolicy":
		return true
	}
	return false
}

// IsAccessDenied reports whether err is a permissions error.
func IsAccessDenied(err error) bool {
	c := ErrorCode(err)
	return c == "AccessDenied" || c == "AccessDeniedException" || c == "UnauthorizedOperation" ||
		strings.Contains(c, "AccessDenied")
}

// IsEmptyAccessDenied reports whether err is a 403 AccessDenied error with no message, which
// Bedrock returns when an Organizations SCP or policy denies a call before model access is checked.
func IsEmptyAccessDenied(err error) bool {
	if !IsAccessDenied(err) {
		return false
	}
	if strings.TrimSpace(ErrorMessage(err)) != "" {
		return false
	}
	var re *awshttp.ResponseError
	if errors.As(err, &re) && re.HTTPStatusCode() != 0 && re.HTTPStatusCode() != 403 {
		return false
	}
	return true
}

// Identity is the readable form of an STS ARN: the session name for assumed roles, the user name
// for IAM users.
func Identity(arn string) string {
	parts := strings.Split(arn, "/")
	return parts[len(parts)-1]
}

// DeletePrefix deletes every object (and version) under prefix; a missing bucket is not an error.
func DeletePrefix(ctx context.Context, c *s3.Client, bucket, prefix string) error {
	in := &s3.ListObjectVersionsInput{Bucket: aws.String(bucket)}
	if prefix != "" {
		in.Prefix = aws.String(prefix)
	}
	p := s3.NewListObjectVersionsPaginator(c, in)
	for p.HasMorePages() {
		r, err := p.NextPage(ctx)
		if IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		var ids []s3types.ObjectIdentifier
		for _, v := range r.Versions {
			ids = append(ids, s3types.ObjectIdentifier{Key: v.Key, VersionId: v.VersionId})
		}
		for _, m := range r.DeleteMarkers {
			ids = append(ids, s3types.ObjectIdentifier{Key: m.Key, VersionId: m.VersionId})
		}
		if len(ids) == 0 {
			continue
		}
		out, err := c.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String(bucket),
			Delete: &s3types.Delete{Objects: ids, Quiet: aws.Bool(true)}})
		if err != nil {
			return err
		}
		if len(out.Errors) > 0 {
			return fmt.Errorf("deleting %s: %s", aws.ToString(out.Errors[0].Key), aws.ToString(out.Errors[0].Message))
		}
	}
	return nil
}

// Describe returns the account of a caller ARN and who it is: an SSO user with its permission
// set, an assumed role and its session, an IAM user or the root user.
func Describe(arn string) (account, who string) {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 6 {
		return "", arn
	}
	account = parts[4]
	res := strings.Split(parts[5], "/")
	switch {
	case res[0] == "root":
		return account, "root user"
	case res[0] == "user":
		return account, "IAM user " + res[len(res)-1]
	case res[0] == "assumed-role" && len(res) == 3:
		if set, ok := strings.CutPrefix(res[1], "AWSReservedSSO_"); ok {
			if i := strings.LastIndex(set, "_"); i > 0 {
				set = set[:i]
			}
			return account, "SSO user " + res[2] + ", permission set " + set
		}
		return account, "role " + res[1] + ", session " + res[2]
	}
	return account, parts[5]
}
