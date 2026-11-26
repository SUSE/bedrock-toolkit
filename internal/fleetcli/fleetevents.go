package fleetcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	stypes "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

// eventsSQS is what fleet init --events calls on SQS.
type eventsSQS interface {
	GetQueueUrl(context.Context, *sqs.GetQueueUrlInput, ...func(*sqs.Options)) (*sqs.GetQueueUrlOutput, error)
	CreateQueue(context.Context, *sqs.CreateQueueInput, ...func(*sqs.Options)) (*sqs.CreateQueueOutput, error)
	GetQueueAttributes(context.Context, *sqs.GetQueueAttributesInput, ...func(*sqs.Options)) (*sqs.GetQueueAttributesOutput, error)
	SetQueueAttributes(context.Context, *sqs.SetQueueAttributesInput, ...func(*sqs.Options)) (*sqs.SetQueueAttributesOutput, error)
	ListQueueTags(context.Context, *sqs.ListQueueTagsInput, ...func(*sqs.Options)) (*sqs.ListQueueTagsOutput, error)
	TagQueue(context.Context, *sqs.TagQueueInput, ...func(*sqs.Options)) (*sqs.TagQueueOutput, error)
	DeleteQueue(context.Context, *sqs.DeleteQueueInput, ...func(*sqs.Options)) (*sqs.DeleteQueueOutput, error)
}

// eventsS3 is what fleet init --events calls on the bucket.
type eventsS3 interface {
	GetBucketNotificationConfiguration(context.Context, *s3.GetBucketNotificationConfigurationInput, ...func(*s3.Options)) (*s3.GetBucketNotificationConfigurationOutput, error)
	PutBucketNotificationConfiguration(context.Context, *s3.PutBucketNotificationConfigurationInput, ...func(*s3.Options)) (*s3.PutBucketNotificationConfigurationOutput, error)
}

func eventsQueues(c *awsx.Clients, region string) eventsSQS {
	return sqs.NewFromConfig(c.Cfg, func(o *sqs.Options) { o.Region = region })
}

// Event queue settings: the web app long-polls, gets 60 s to handle a message, and a message that
// fails 5 times goes to the dead-letter queue, kept 14 days.
const (
	eventsVisibility  = "60"
	eventsWait        = "20"
	eventsMaxReceives = 5
	dlqRetention      = "1209600"
)

var eventsS3Events = []stypes.Event{"s3:ObjectCreated:*", "s3:ObjectRemoved:*"}

type queueState struct {
	url   string
	attrs map[string]string
	tags  map[string]string
}

func readQueue(ctx context.Context, sq eventsSQS, name string) (*queueState, error) {
	u, err := sq.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String(name)})
	var missing *sqstypes.QueueDoesNotExist
	if errors.As(err, &missing) || awsx.ErrorCode(err) == "AWS.SimpleQueueService.NonExistentQueue" {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading queue %s: %w", name, err)
	}
	q := &queueState{url: aws.ToString(u.QueueUrl)}
	a, err := sq.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: u.QueueUrl,
		AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameAll}})
	if err != nil {
		return nil, fmt.Errorf("reading queue %s: %w", name, err)
	}
	q.attrs = a.Attributes
	t, err := sq.ListQueueTags(ctx, &sqs.ListQueueTagsInput{QueueUrl: u.QueueUrl})
	if err != nil {
		return nil, fmt.Errorf("reading the tags of queue %s: %w", name, err)
	}
	q.tags = t.Tags
	return q, nil
}

// drift lists the attributes of q that differ from want, and returns them to set.
func drift(q *queueState, want map[string]string) ([]string, map[string]string) {
	var why []string
	set := map[string]string{}
	for _, k := range slices.Sorted(func(yield func(string) bool) {
		for k := range want {
			if !yield(k) {
				return
			}
		}
	}) {
		have := q.attrs[k]
		same := have == want[k]
		switch k {
		case string(sqstypes.QueueAttributeNamePolicy):
			same = have != "" && policy.Equal(have, want[k])
		case string(sqstypes.QueueAttributeNameRedrivePolicy):
			same = sameJSON(have, want[k])
		}
		if !same {
			why = append(why, k)
			set[k] = want[k]
		}
	}
	return why, set
}

// sameJSON compares two JSON objects' fields as text: SQS takes maxReceiveCount as "5" and
// returns it as 5.
func sameJSON(a, b string) bool {
	var x, y map[string]any
	if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil || len(x) != len(y) {
		return false
	}
	for k, v := range x {
		w, ok := y[k]
		if !ok || fmt.Sprint(v) != fmt.Sprint(w) {
			return false
		}
	}
	return true
}

func ourNotification(cfg *s3.GetBucketNotificationConfigurationOutput) (stypes.QueueConfiguration, bool) {
	if cfg == nil {
		return stypes.QueueConfiguration{}, false
	}
	for _, q := range cfg.QueueConfigurations {
		if aws.ToString(q.Id) == fleet.EventsNotificationID {
			return q, true
		}
	}
	return stypes.QueueConfiguration{}, false
}

func wantNotification(queueARN string) stypes.QueueConfiguration {
	return stypes.QueueConfiguration{Id: aws.String(fleet.EventsNotificationID), QueueArn: aws.String(queueARN), Events: eventsS3Events,
		Filter: &stypes.NotificationConfigurationFilter{Key: &stypes.S3KeyFilter{FilterRules: []stypes.FilterRule{
			{Name: stypes.FilterRuleNameSuffix, Value: aws.String(".json")}}}}}
}

func sameNotification(a, b stypes.QueueConfiguration) bool {
	rules := func(q stypes.QueueConfiguration) []string {
		var out []string
		if q.Filter != nil && q.Filter.Key != nil {
			for _, r := range q.Filter.Key.FilterRules {
				out = append(out, string(r.Name)+"="+aws.ToString(r.Value))
			}
		}
		slices.Sort(out)
		return out
	}
	ea, eb := slices.Clone(a.Events), slices.Clone(b.Events)
	slices.Sort(ea)
	slices.Sort(eb)
	return aws.ToString(a.QueueArn) == aws.ToString(b.QueueArn) && slices.Equal(ea, eb) && slices.EqualFunc(rules(a), rules(b),
		strings.EqualFold)
}

// putNotification sets the bucket's notifications to cfg's with ours replaced by mine (nil: removed).
func putNotification(ctx context.Context, s3n eventsS3, bucket, owner string, mine *stypes.QueueConfiguration) error {
	cur, err := s3n.GetBucketNotificationConfiguration(ctx, &s3.GetBucketNotificationConfigurationInput{Bucket: aws.String(bucket),
		ExpectedBucketOwner: aws.String(owner)})
	if err != nil {
		return fmt.Errorf("reading the notifications of %s: %w", bucket, err)
	}
	var queues []stypes.QueueConfiguration
	for _, q := range cur.QueueConfigurations {
		if aws.ToString(q.Id) != fleet.EventsNotificationID {
			queues = append(queues, q)
		}
	}
	if mine != nil {
		queues = append(queues, *mine)
	}
	_, err = s3n.PutBucketNotificationConfiguration(ctx, &s3.PutBucketNotificationConfigurationInput{Bucket: aws.String(bucket),
		ExpectedBucketOwner: aws.String(owner), NotificationConfiguration: &stypes.NotificationConfiguration{
			QueueConfigurations: queues, TopicConfigurations: cur.TopicConfigurations,
			LambdaFunctionConfigurations: cur.LambdaFunctionConfigurations, EventBridgeConfiguration: cur.EventBridgeConfiguration}})
	if err != nil {
		return fmt.Errorf("setting the notifications of %s: %w", bucket, err)
	}
	return nil
}

// eventsItems returns the plan for the report bucket's event queue. want is nil to keep the
// queue as it is (fixed when it exists), true to make it and false to remove it.
func eventsItems(ctx context.Context, sq eventsSQS, s3n eventsS3, account, region, bucket string, bucketExists bool, want *bool) ([]*plan.Item, error) {
	name := fleet.EventsQueueName(bucket)
	dlqName := name + "-dlq"
	arn := func(n string) string { return fmt.Sprintf("arn:aws:sqs:%s:%s:%s", region, account, n) }
	q, err := readQueue(ctx, sq, name)
	if err != nil && want == nil && awsx.IsAccessDenied(err) {
		// Without --events, an admin with no SQS rights has no queue to keep.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	dlq, err := readQueue(ctx, sq, dlqName)
	if err != nil {
		return nil, err
	}
	var notif *s3.GetBucketNotificationConfigurationOutput
	if bucketExists {
		if notif, err = s3n.GetBucketNotificationConfiguration(ctx, &s3.GetBucketNotificationConfigurationInput{Bucket: aws.String(bucket),
			ExpectedBucketOwner: aws.String(account)}); err != nil {
			return nil, fmt.Errorf("reading the notifications of %s: %w", bucket, err)
		}
	}
	have, haveNotif := ourNotification(notif)
	on := q != nil || dlq != nil || haveNotif
	if want != nil {
		on = *want
	}
	qi := &plan.Item{Section: "account", Target: "event queue " + name, Op: plan.OK}
	di := &plan.Item{Section: "account", Target: "dead-letter queue " + dlqName, Op: plan.OK}
	ni := &plan.Item{Section: "account", Target: "events of " + bucket, Op: plan.OK}

	if !on {
		var items []*plan.Item
		if haveNotif {
			ni.Op, ni.Details = plan.Delete, []string{"stop sending events to " + name}
			ni.Apply = func(ctx context.Context) error { return putNotification(ctx, s3n, bucket, account, nil) }
			items = append(items, ni)
		}
		for _, d := range []struct {
			it *plan.Item
			q  *queueState
		}{{qi, q}, {di, dlq}} {
			if d.q == nil {
				continue
			}
			u := d.q.url
			d.it.Op, d.it.Details = plan.Delete, []string{"delete (the web app falls back to pulling the bucket)"}
			d.it.Apply = func(ctx context.Context) error {
				if _, err := sq.DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: aws.String(u)}); err != nil {
					return fmt.Errorf("deleting queue %s: %w", u, err)
				}
				return nil
			}
			items = append(items, d.it)
		}
		return items, nil
	}

	tags := map[string]string{policy.ReportEventsTag: bucket}
	dlqAttrs := map[string]string{string(sqstypes.QueueAttributeNameSqsManagedSseEnabled): "true",
		string(sqstypes.QueueAttributeNameMessageRetentionPeriod): dlqRetention}
	redrive, _ := json.Marshal(map[string]any{"deadLetterTargetArn": arn(dlqName), "maxReceiveCount": strconv.Itoa(eventsMaxReceives)})
	qAttrs := map[string]string{string(sqstypes.QueueAttributeNameSqsManagedSseEnabled): "true",
		string(sqstypes.QueueAttributeNameVisibilityTimeout):             eventsVisibility,
		string(sqstypes.QueueAttributeNameReceiveMessageWaitTimeSeconds): eventsWait,
		string(sqstypes.QueueAttributeNameRedrivePolicy):                 string(redrive),
		string(sqstypes.QueueAttributeNamePolicy):                        policy.ReportEventsQueuePolicy(arn(name), bucket, account)}

	queueItem := func(it *plan.Item, st *queueState, qname string, attrs map[string]string, what string) {
		if st == nil {
			it.Op, it.Details = plan.Create, []string{what}
			it.Apply = func(ctx context.Context) error {
				if _, err := sq.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String(qname), Attributes: attrs, Tags: tags}); err != nil {
					return fmt.Errorf("creating queue %s: %w", qname, err)
				}
				return nil
			}
			return
		}
		why, set := drift(st, attrs)
		retag := st.tags[policy.ReportEventsTag] != bucket
		if len(why) == 0 && !retag {
			return
		}
		it.Op = plan.Update
		for _, k := range why {
			it.Details = append(it.Details, "fix "+k)
		}
		if retag {
			it.Details = append(it.Details, "tag "+policy.ReportEventsTag)
		}
		u := st.url
		it.Apply = func(ctx context.Context) error {
			if len(set) > 0 {
				if _, err := sq.SetQueueAttributes(ctx, &sqs.SetQueueAttributesInput{QueueUrl: aws.String(u), Attributes: set}); err != nil {
					return fmt.Errorf("updating queue %s: %w", qname, err)
				}
			}
			if retag {
				if _, err := sq.TagQueue(ctx, &sqs.TagQueueInput{QueueUrl: aws.String(u), Tags: tags}); err != nil {
					return fmt.Errorf("tagging queue %s: %w", qname, err)
				}
			}
			return nil
		}
	}
	queueItem(di, dlq, dlqName, dlqAttrs, "keeps events the web app failed on for 14 days")
	queueItem(qi, q, name, qAttrs, "SSE, only "+bucket+" may send, tag "+policy.ReportEventsTag)
	mine := wantNotification(arn(name))
	switch {
	case !haveNotif:
		ni.Op, ni.Details = plan.Create, []string{"send created and deleted .json objects to " + name}
	case !sameNotification(have, mine):
		ni.Op, ni.Details = plan.Update, []string{"send created and deleted .json objects to " + name}
	}
	if ni.Op != plan.OK {
		// After the queue's policy: S3 checks it may send to the queue.
		ni.Apply = func(ctx context.Context) error { return putNotification(ctx, s3n, bucket, account, &mine) }
	}
	return []*plan.Item{di, qi, ni}, nil
}
