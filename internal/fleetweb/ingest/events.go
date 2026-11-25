package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// SQS is the part of the SQS API the app uses.
type SQS interface {
	ReceiveMessage(context.Context, *sqs.ReceiveMessageInput, ...func(*sqs.Options)) (*sqs.ReceiveMessageOutput, error)
	DeleteMessage(context.Context, *sqs.DeleteMessageInput, ...func(*sqs.Options)) (*sqs.DeleteMessageOutput, error)
	GetQueueAttributes(context.Context, *sqs.GetQueueAttributesInput, ...func(*sqs.Options)) (*sqs.GetQueueAttributesOutput, error)
	ListQueues(context.Context, *sqs.ListQueuesInput, ...func(*sqs.Options)) (*sqs.ListQueuesOutput, error)
	ListQueueTags(context.Context, *sqs.ListQueueTagsInput, ...func(*sqs.Options)) (*sqs.ListQueueTagsOutput, error)
}

// Discover finds the queue fleet init --events made for bucket: the queue named
// fleet.EventsQueueName(bucket) (or a longer name starting so) tagged
// bedrock-admin:report-events=<bucket>. It returns "" when there is none. A queue whose tags the app
// may not read (another bucket's, with a least-privilege role) is skipped; the first such error is
// returned only when no queue matches.
func Discover(ctx context.Context, q SQS, bucket string) (string, error) {
	var token *string
	var firstErr error
	for {
		l, err := q.ListQueues(ctx, &sqs.ListQueuesInput{QueueNamePrefix: aws.String(fleet.EventsQueueName(bucket)), NextToken: token, MaxResults: aws.Int32(1000)})
		if err != nil {
			return "", fmt.Errorf("listing SQS queues: %w", err)
		}
		for _, u := range l.QueueUrls {
			t, err := q.ListQueueTags(ctx, &sqs.ListQueueTagsInput{QueueUrl: aws.String(u)})
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("reading the tags of %s: %w", u, err)
				}
				continue
			}
			if t.Tags[policy.ReportEventsTag] == bucket {
				return u, nil
			}
		}
		if l.NextToken == nil {
			return "", firstErr
		}
		token = l.NextToken
	}
}

// Probe checks the queue exists and the app may use it.
func Probe(ctx context.Context, q SQS, queueURL string) error {
	_, err := q.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: aws.String(queueURL),
		AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameQueueArn}})
	if err != nil {
		return fmt.Errorf("reading queue %s: %w", queueURL, err)
	}
	return nil
}

// s3Event is an S3 event notification, or the test event S3 sends when the notification is set.
type s3Event struct {
	Event   string `json:"Event"`
	Records []struct {
		EventName string `json:"eventName"`
		S3        struct {
			Bucket struct {
				Name string `json:"name"`
			} `json:"bucket"`
			Object struct {
				Key string `json:"key"`
			} `json:"object"`
		} `json:"s3"`
	} `json:"Records"`
}

// Consumer reads S3 notifications from a queue and fetches the objects they name.
type Consumer struct {
	SQS      SQS
	QueueURL string
	In       *Ingester
	// Workers bounds the messages handled at once (default 8); the consumer receives only as many
	// as it has free workers, so a slow store slows the queue down instead of piling up work.
	Workers int
	// Wait is the long poll (default 20s; negative for none).
	Wait time.Duration
	// MaxFailures is how many receives in a row may fail before Run gives up (default 3).
	MaxFailures int
	// RetryDelay is the pause after a failed receive, times the failures in a row (default 1s).
	RetryDelay time.Duration
	// OnReceive is called after each successful receive.
	OnReceive func()
	Log       *slog.Logger
}

// Run consumes the queue until ctx ends (it returns nil) or receiving fails MaxFailures times in a
// row (it returns the last error, so the caller can fall back to pulling). A message is deleted
// only once every object it names is stored; one that keeps failing goes to the dead-letter queue.
func (c *Consumer) Run(ctx context.Context) error {
	workers := c.Workers
	if workers <= 0 {
		workers = 8
	}
	maxFail := c.MaxFailures
	if maxFail <= 0 {
		maxFail = 3
	}
	wait := int32(20) // c.Wait < 0: no long poll
	if c.Wait != 0 {
		wait = int32(max(0, c.Wait/time.Second))
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	defer wg.Wait()
	failures := 0
	for {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return nil
		}
		n := 1
	more:
		for n < min(workers, 10) {
			select {
			case sem <- struct{}{}:
				n++
			default:
				break more
			}
		}
		out, err := c.SQS.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: aws.String(c.QueueURL),
			MaxNumberOfMessages: int32(n), WaitTimeSeconds: wait})
		got := 0
		if err == nil {
			got = len(out.Messages)
		}
		for range n - got {
			<-sem
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			failures++
			if failures >= maxFail {
				return fmt.Errorf("receiving from %s: %w", c.QueueURL, err)
			}
			delay := c.RetryDelay
			if delay <= 0 {
				delay = time.Second
			}
			if !sleep(ctx, time.Duration(failures)*delay) {
				return nil
			}
			continue
		}
		failures = 0
		if c.OnReceive != nil {
			c.OnReceive()
		}
		for _, m := range out.Messages {
			wg.Go(func() {
				defer func() { <-sem }()
				c.handle(ctx, m)
			})
		}
	}
}

func (c *Consumer) handle(ctx context.Context, m sqstypes.Message) {
	if err := c.process(ctx, aws.ToString(m.Body)); err != nil {
		c.log().Warn("event not handled; it will be retried", "message", aws.ToString(m.MessageId), "error", err)
		return
	}
	if _, err := c.SQS.DeleteMessage(ctx, &sqs.DeleteMessageInput{QueueUrl: aws.String(c.QueueURL), ReceiptHandle: m.ReceiptHandle}); err != nil {
		c.log().Warn("can't delete a handled event; it will be handled again", "message", aws.ToString(m.MessageId), "error", err)
	}
}

func (c *Consumer) process(ctx context.Context, body string) error {
	var ev s3Event
	if err := json.Unmarshal([]byte(body), &ev); err != nil {
		return fmt.Errorf("not an S3 event: %w", err)
	}
	if ev.Event == "s3:TestEvent" {
		return nil
	}
	if len(ev.Records) == 0 {
		return errors.New("not an S3 event: no records")
	}
	var errs []error
	for _, r := range ev.Records {
		if r.S3.Bucket.Name != c.In.Bucket {
			continue
		}
		key, err := url.QueryUnescape(r.S3.Object.Key)
		if err != nil {
			errs = append(errs, fmt.Errorf("key %q: %w", r.S3.Object.Key, err))
			continue
		}
		if _, err := c.In.Fetch(ctx, key); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *Consumer) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

// sleep waits d or until ctx ends; it reports whether ctx is still alive.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
