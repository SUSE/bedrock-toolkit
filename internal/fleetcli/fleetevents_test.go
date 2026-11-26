package fleetcli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	stypes "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/aws/smithy-go"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

type fakeQueue struct {
	attrs, tags map[string]string
}

type fakeSQS struct {
	queues map[string]*fakeQueue // by name
	denied bool
}

func (f *fakeSQS) name(u *string) string { return strings.TrimPrefix(aws.ToString(u), "https://sqs/") }

func (f *fakeSQS) GetQueueUrl(_ context.Context, in *sqs.GetQueueUrlInput, _ ...func(*sqs.Options)) (*sqs.GetQueueUrlOutput, error) {
	if f.denied {
		return nil, &smithy.GenericAPIError{Code: "AccessDenied"}
	}
	if f.queues[aws.ToString(in.QueueName)] == nil {
		return nil, &sqstypes.QueueDoesNotExist{}
	}
	return &sqs.GetQueueUrlOutput{QueueUrl: aws.String("https://sqs/" + aws.ToString(in.QueueName))}, nil
}

func (f *fakeSQS) CreateQueue(_ context.Context, in *sqs.CreateQueueInput, _ ...func(*sqs.Options)) (*sqs.CreateQueueOutput, error) {
	f.queues[aws.ToString(in.QueueName)] = &fakeQueue{attrs: in.Attributes, tags: in.Tags}
	return &sqs.CreateQueueOutput{}, nil
}

func (f *fakeSQS) GetQueueAttributes(_ context.Context, in *sqs.GetQueueAttributesInput, _ ...func(*sqs.Options)) (*sqs.GetQueueAttributesOutput, error) {
	return &sqs.GetQueueAttributesOutput{Attributes: f.queues[f.name(in.QueueUrl)].attrs}, nil
}

func (f *fakeSQS) SetQueueAttributes(_ context.Context, in *sqs.SetQueueAttributesInput, _ ...func(*sqs.Options)) (*sqs.SetQueueAttributesOutput, error) {
	for k, v := range in.Attributes {
		f.queues[f.name(in.QueueUrl)].attrs[k] = v
	}
	return &sqs.SetQueueAttributesOutput{}, nil
}

func (f *fakeSQS) ListQueueTags(_ context.Context, in *sqs.ListQueueTagsInput, _ ...func(*sqs.Options)) (*sqs.ListQueueTagsOutput, error) {
	return &sqs.ListQueueTagsOutput{Tags: f.queues[f.name(in.QueueUrl)].tags}, nil
}

func (f *fakeSQS) TagQueue(_ context.Context, in *sqs.TagQueueInput, _ ...func(*sqs.Options)) (*sqs.TagQueueOutput, error) {
	q := f.queues[f.name(in.QueueUrl)]
	if q.tags == nil {
		q.tags = map[string]string{}
	}
	for k, v := range in.Tags {
		q.tags[k] = v
	}
	return &sqs.TagQueueOutput{}, nil
}

func (f *fakeSQS) DeleteQueue(_ context.Context, in *sqs.DeleteQueueInput, _ ...func(*sqs.Options)) (*sqs.DeleteQueueOutput, error) {
	delete(f.queues, f.name(in.QueueUrl))
	return &sqs.DeleteQueueOutput{}, nil
}

type fakeNotif struct {
	cfg stypes.NotificationConfiguration
}

func (f *fakeNotif) GetBucketNotificationConfiguration(context.Context, *s3.GetBucketNotificationConfigurationInput, ...func(*s3.Options)) (*s3.GetBucketNotificationConfigurationOutput, error) {
	return &s3.GetBucketNotificationConfigurationOutput{QueueConfigurations: f.cfg.QueueConfigurations,
		TopicConfigurations: f.cfg.TopicConfigurations}, nil
}

func (f *fakeNotif) PutBucketNotificationConfiguration(_ context.Context, in *s3.PutBucketNotificationConfigurationInput, _ ...func(*s3.Options)) (*s3.PutBucketNotificationConfigurationOutput, error) {
	f.cfg = *in.NotificationConfiguration
	return &s3.PutBucketNotificationConfigurationOutput{}, nil
}

func applyItems(t *testing.T, items []*plan.Item) {
	t.Helper()
	for _, it := range items {
		if it.Apply != nil {
			if err := it.Apply(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func opList(items []*plan.Item) string {
	var out []string
	for _, it := range items {
		out = append(out, string(it.Op)+" "+it.Target)
	}
	return strings.Join(out, "; ")
}

func TestEventsItems(t *testing.T) {
	const acct, region, bucket = "111122223333", "us-west-2", "reports.example"
	name := fleet.EventsQueueName(bucket)
	on, off := true, false
	sq := &fakeSQS{queues: map[string]*fakeQueue{}}
	other := stypes.QueueConfiguration{Id: aws.String("someone-else"), QueueArn: aws.String("arn:aws:sqs:us-west-2:111122223333:other"),
		Events: []stypes.Event{"s3:ObjectCreated:Put"}}
	n := &fakeNotif{cfg: stypes.NotificationConfiguration{QueueConfigurations: []stypes.QueueConfiguration{other}}}
	run := func(want *bool) []*plan.Item {
		t.Helper()
		items, err := eventsItems(context.Background(), sq, n, acct, region, bucket, true, want)
		if err != nil {
			t.Fatal(err)
		}
		return items
	}

	// Unset with no queue: nothing.
	if items := run(nil); len(items) != 0 {
		t.Fatalf("unset: %s", opList(items))
	}
	// Unset without SQS rights: nothing, no error.
	sq.denied = true
	if items := run(nil); len(items) != 0 {
		t.Fatalf("denied: %s", opList(items))
	}
	sq.denied = false

	// --events: the DLQ before the queue, the notification last (S3 checks the queue's policy).
	items := run(&on)
	if got := opList(items); got != "create dead-letter queue "+name+"-dlq; create event queue "+name+"; create events of "+bucket {
		t.Fatal(got)
	}
	applyItems(t, items)
	q := sq.queues[name]
	if q.tags[policy.ReportEventsTag] != bucket || q.attrs["SqsManagedSseEnabled"] != "true" {
		t.Errorf("queue: %v", q)
	}
	var pol struct{ Statement []map[string]any }
	if err := json.Unmarshal([]byte(q.attrs["Policy"]), &pol); err != nil {
		t.Fatal(err)
	}
	cond, _ := json.Marshal(pol.Statement[0]["Condition"])
	if !strings.Contains(string(cond), "arn:aws:s3:::"+bucket) || !strings.Contains(string(cond), acct) {
		t.Errorf("policy not restricted to the bucket: %s", cond)
	}
	if !strings.Contains(q.attrs["RedrivePolicy"], name+"-dlq") {
		t.Errorf("redrive: %s", q.attrs["RedrivePolicy"])
	}
	if len(n.cfg.QueueConfigurations) != 2 || aws.ToString(n.cfg.QueueConfigurations[0].Id) != "someone-else" {
		t.Errorf("others' notifications must be kept: %+v", n.cfg.QueueConfigurations)
	}

	// Again, and unset: no changes (S3 capitalizes filter names).
	n.cfg.QueueConfigurations[1].Filter.Key.FilterRules[0].Name = "Suffix"
	for _, w := range []*bool{&on, nil} {
		for _, it := range run(w) {
			if it.Op != plan.OK {
				t.Errorf("second run: %s", opList(run(w)))
			}
		}
	}

	// Drift: unset still fixes an existing queue's policy and tag.
	q.attrs["Policy"] = `{"Version":"2012-10-17","Statement":[]}`
	delete(q.tags, policy.ReportEventsTag)
	items = run(nil)
	if items[1].Op != plan.Update || !strings.Contains(items[1].Summary(), "fix Policy") || !strings.Contains(items[1].Summary(), "tag ") {
		t.Fatalf("drift: %s %s", opList(items), items[1].Summary())
	}
	applyItems(t, items)
	if q.tags[policy.ReportEventsTag] != bucket || !strings.Contains(q.attrs["Policy"], "ReportBucketSendsEvents") {
		t.Error("drift not fixed")
	}

	// --events=false: the notification first, then the queues; others' notification stays.
	items = run(&off)
	if got := opList(items); got != "delete events of "+bucket+"; delete event queue "+name+"; delete dead-letter queue "+name+"-dlq" {
		t.Fatal(got)
	}
	applyItems(t, items)
	if len(sq.queues) != 0 || len(n.cfg.QueueConfigurations) != 1 || aws.ToString(n.cfg.QueueConfigurations[0].Id) != "someone-else" {
		t.Errorf("after removal: %v %+v", sq.queues, n.cfg.QueueConfigurations)
	}
	if items := run(&off); len(items) != 0 {
		t.Errorf("removed twice: %s", opList(items))
	}
}

func TestReportEventsQueuePolicy(t *testing.T) {
	p := policy.ReportEventsQueuePolicy("arn:aws:sqs:us-west-2:111122223333:q", "b", "111122223333")
	if !strings.Contains(p, `"aws:SourceArn":"arn:aws:s3:::b"`) || !strings.Contains(p, `"sqs:SendMessage"`) || strings.Contains(p, `"sqs:ReceiveMessage"`) {
		t.Error(p)
	}
}

func TestSameJSONRedrive(t *testing.T) {
	want := `{"deadLetterTargetArn":"arn:aws:sqs:us-west-2:111122223333:q-dlq","maxReceiveCount":"5"}`
	if !sameJSON(`{"maxReceiveCount":5,"deadLetterTargetArn":"arn:aws:sqs:us-west-2:111122223333:q-dlq"}`, want) {
		t.Error("SQS's number form differs")
	}
	if sameJSON(`{"deadLetterTargetArn":"arn:aws:sqs:us-west-2:111122223333:q-dlq","maxReceiveCount":3}`, want) ||
		sameJSON(`{"deadLetterTargetArn":"arn:aws:sqs:us-west-2:111122223333:q-dlq"}`, want) || sameJSON("", want) {
		t.Error("a different policy is the same")
	}
}
