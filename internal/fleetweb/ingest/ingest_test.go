package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
	"github.com/SUSE/bedrock-toolkit/internal/policy"
)

const bucket = "fleet-reports.example"

type obj struct {
	body string
	etag string
	lm   time.Time
}

type fakeS3 struct {
	mu   sync.Mutex
	objs map[string]obj
	gets []string
	n    int
}

func newS3() *fakeS3 { return &fakeS3{objs: map[string]obj{}} }

func (f *fakeS3) put(key, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	f.objs[key] = obj{body: body, etag: fmt.Sprintf(`"e%d"`, f.n), lm: time.Now().Add(-time.Second)}
}

func (f *fakeS3) del(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objs, key)
}

func (f *fakeS3) fetched() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	g := slices.Clone(f.gets)
	slices.Sort(g)
	f.gets = nil
	return g
}

func (f *fakeS3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if aws.ToString(in.Bucket) != bucket {
		return nil, errors.New("wrong bucket")
	}
	keys := slices.Sorted(maps.Keys(f.objs))
	out := &s3.ListObjectsV2Output{IsTruncated: aws.Bool(false)}
	// Two pages, to cover pagination.
	start := 0
	if in.ContinuationToken != nil {
		start = 2
	} else if len(keys) > 2 {
		out.IsTruncated, out.NextContinuationToken = aws.Bool(true), aws.String("p2")
		keys = keys[:2]
	}
	for _, k := range keys[min(start, len(keys)):] {
		o := f.objs[k]
		out.Contents = append(out.Contents, s3types.Object{Key: aws.String(k), ETag: aws.String(o.etag), LastModified: aws.Time(o.lm)})
	}
	return out, nil
}

func (f *fakeS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := aws.ToString(in.Key)
	f.gets = append(f.gets, k)
	o, ok := f.objs[k]
	if !ok {
		return nil, &s3types.NoSuchKey{}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(strings.NewReader(o.body)), ETag: aws.String(o.etag), LastModified: aws.Time(o.lm)}, nil
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open("sqlite:" + filepath.Join(t.TempDir(), "f.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

func kinds(t *testing.T, s *store.Store) map[string]string {
	t.Helper()
	objs, err := s.Load(context.Background(), "0000-00")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, o := range objs {
		out[o.Key] = o.Kind
	}
	return out
}

const (
	reportA  = `{"schema":1,"account":"111122223333","id":"a","region":"us-west-2"}`
	usageA   = `{"schema":1,"account":"111122223333","id":"a","month":"2026-05"}`
	groupE   = `{"schema":1,"name":"eng","members":["111122223333/a"],"access_point":"bedrock-eng"}`
	accountA = `{"schema":1,"account":"111122223333","roles":["arn:aws:iam::111122223333:role/acct-admins"]}`
)

func TestClassify(t *testing.T) {
	for key, want := range map[string]string{
		"111122223333/a.json":               store.KindReport,
		"111122223333/a/usage/2026-05.json": store.KindUsage,
		"_groups/eng.json":                  store.KindGroup,
		"_accounts/111122223333.json":       store.KindAccount,
		"_accounts/_default.json":           store.KindAccountDefaults,
		"_accounts/x/111122223333.json":     "",
		"111122223333/a/usage/2026-5.json":  "",
		"1111/a.json":                       "",
		"111122223333/a.txt":                "",
		"_groups/x/y.json":                  "",
		"other/thing.json":                  "",
	} {
		kind, _, ok := Classify(key)
		if kind != want || ok != (want != "") {
			t.Errorf("Classify(%q) = %q, %v; want %q", key, kind, ok, want)
		}
	}
	if _, m, _ := Classify("111122223333/a/usage/2026-05.json"); m != "2026-05" {
		t.Errorf("month = %q", m)
	}
}

func TestCheck(t *testing.T) {
	for _, c := range []struct{ key, kind, body, err string }{
		{"111122223333/a.json", store.KindReport, reportA, ""},
		{"111122223333/b.json", store.KindReport, reportA, "says it is account 111122223333, id a"},
		{"111122223333/a.json", store.KindReport, `nope`, "not a report"},
		{"111122223333/a/usage/2026-05.json", store.KindUsage, usageA, ""},
		{"111122223333/a/usage/2026-04.json", store.KindUsage, usageA, "month 2026-05"},
		{"_groups/eng.json", store.KindGroup, groupE, ""},
		{"_groups/ops.json", store.KindGroup, groupE, `group "eng"`},
		{"_groups/eng.json", store.KindGroup, `{"schema":1,"name":"eng","members":["bad"]}`, "member"},
		{"_accounts/111122223333.json", store.KindAccount, accountA, ""},
		{"_accounts/444455556666.json", store.KindAccount, accountA, `account "111122223333"`},
		{"_accounts/111122223333.json", store.KindAccount, `{"schema":1,"account":"111122223333"}`, "no roles"},
		{"_accounts/_default.json", store.KindAccountDefaults, `{"schema":1,"roles":["AWSReservedSSO_AWSAdministratorAccess_*"]}`, ""},
		{"_accounts/_default.json", store.KindAccountDefaults, `{"schema":1}`, "no roles"},
		{"_accounts/_default.json", store.KindAccountDefaults, `{"schema":1,"roles":["*"]}`, "bare *"},
		{"_accounts/_default.json", store.KindAccountDefaults, `{"schema":1,"roles":["arn:aws:iam::111122223333:role/Admin"]}`, "not an ARN"},
	} {
		err := Check(c.key, c.kind, []byte(c.body))
		if (c.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Errorf("Check(%s) = %v, want %q", c.key, err, c.err)
		}
	}
}

func TestSyncFetchesOnlyChangesAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	f, s := newS3(), newStore(t)
	f.put("111122223333/a.json", reportA)
	f.put("111122223333/a/usage/2026-05.json", usageA)
	f.put("_groups/eng.json", groupE)
	f.put("111122223333/b.json", reportA) // wrong content
	f.put("README.txt", "ignored")
	changes := 0
	in := &Ingester{S3: f, Bucket: bucket, Store: s, Workers: 2, OnChange: func() { changes++ }}

	res, err := in.Sync(ctx)
	if err != nil || res.Listed != 4 || res.Fetched != 4 || changes != 1 {
		t.Fatalf("first sync = %+v, %v, changes %d", res, err, changes)
	}
	want := map[string]string{"111122223333/a.json": store.KindReport, "111122223333/a/usage/2026-05.json": store.KindUsage,
		"_groups/eng.json": store.KindGroup, "111122223333/b.json": store.KindInvalid}
	if got := kinds(t, s); !maps.Equal(got, want) {
		t.Fatalf("stored %v", got)
	}
	f.fetched()

	// Nothing changed: nothing fetched, nothing written.
	g0, _ := s.Generation(ctx)
	if res, err := in.Sync(ctx); err != nil || res.Fetched != 0 || changes != 1 {
		t.Fatalf("second sync = %+v, %v", res, err)
	}
	if got := f.fetched(); len(got) != 0 {
		t.Fatalf("fetched %v", got)
	}
	if g, _ := s.Generation(ctx); g != g0 {
		t.Fatal("unchanged sync bumped the generation")
	}

	// One changed, one deleted.
	f.put("111122223333/a.json", strings.Replace(reportA, `"us-west-2"`, `"eu-west-1"`, 1))
	f.del("_groups/eng.json")
	res, err = in.Sync(ctx)
	if err != nil || res.Fetched != 1 || res.Deleted != 1 {
		t.Fatalf("third sync = %+v, %v", res, err)
	}
	if got := f.fetched(); !slices.Equal(got, []string{"111122223333/a.json"}) {
		t.Fatalf("fetched %v", got)
	}
	if _, ok := kinds(t, s)["_groups/eng.json"]; ok {
		t.Fatal("deleted group still stored")
	}

	// Replaying an event for an unchanged object writes nothing.
	if ch, err := in.Fetch(ctx, "111122223333/a.json"); err != nil || ch {
		t.Fatalf("replay = %v, %v", ch, err)
	}
	// An event for a gone object deletes it.
	f.del("111122223333/a.json")
	if ch, err := in.Fetch(ctx, "111122223333/a.json"); err != nil || !ch {
		t.Fatalf("gone = %v, %v", ch, err)
	}
}

type fakeSQS struct {
	mu       sync.Mutex
	queue    []sqstypes.Message
	deleted  []string
	failRecv error
	failAttr error
	recvs    int
	tags     map[string]map[string]string
}

func (q *fakeSQS) send(body string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	id := fmt.Sprint(len(q.queue) + len(q.deleted))
	q.queue = append(q.queue, sqstypes.Message{MessageId: aws.String(id), ReceiptHandle: aws.String("r" + id), Body: aws.String(body)})
}

func (q *fakeSQS) setFail(err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.failRecv = err
}

func (q *fakeSQS) state() (queued int, deleted []string, recvs int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.queue), slices.Clone(q.deleted), q.recvs
}

func (q *fakeSQS) ReceiveMessage(ctx context.Context, in *sqs.ReceiveMessageInput, _ ...func(*sqs.Options)) (*sqs.ReceiveMessageOutput, error) {
	q.mu.Lock()
	q.recvs++
	if q.failRecv != nil {
		err := q.failRecv
		q.mu.Unlock()
		return nil, err
	}
	n := min(int(in.MaxNumberOfMessages), len(q.queue))
	// Received messages stay invisible until deleted; the test doesn't redeliver them.
	msgs := slices.Clone(q.queue[:n])
	q.queue = q.queue[n:]
	q.mu.Unlock()
	if n == 0 {
		select {
		case <-time.After(5 * time.Millisecond):
		case <-ctx.Done():
		}
	}
	return &sqs.ReceiveMessageOutput{Messages: msgs}, nil
}

func (q *fakeSQS) DeleteMessage(_ context.Context, in *sqs.DeleteMessageInput, _ ...func(*sqs.Options)) (*sqs.DeleteMessageOutput, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.deleted = append(q.deleted, aws.ToString(in.ReceiptHandle))
	return &sqs.DeleteMessageOutput{}, nil
}

func (q *fakeSQS) GetQueueAttributes(context.Context, *sqs.GetQueueAttributesInput, ...func(*sqs.Options)) (*sqs.GetQueueAttributesOutput, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return &sqs.GetQueueAttributesOutput{}, q.failAttr
}

func (q *fakeSQS) ListQueues(_ context.Context, in *sqs.ListQueuesInput, _ ...func(*sqs.Options)) (*sqs.ListQueuesOutput, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []string
	for u := range q.tags {
		if strings.Contains(u, "/"+aws.ToString(in.QueueNamePrefix)) {
			out = append(out, u)
		}
	}
	slices.Sort(out)
	return &sqs.ListQueuesOutput{QueueUrls: out}, nil
}

func (q *fakeSQS) ListQueueTags(_ context.Context, in *sqs.ListQueueTagsInput, _ ...func(*sqs.Options)) (*sqs.ListQueueTagsOutput, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.tags[aws.ToString(in.QueueUrl)] == nil {
		return nil, errors.New("AccessDenied")
	}
	return &sqs.ListQueueTagsOutput{Tags: q.tags[aws.ToString(in.QueueUrl)]}, nil
}

func event(name, bkt, key string) string {
	b, _ := json.Marshal(map[string]any{"Records": []any{map[string]any{"eventName": name,
		"s3": map[string]any{"bucket": map[string]any{"name": bkt}, "object": map[string]any{"key": url.QueryEscape(key)}}}}})
	return string(b)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestConsumerDeletesOnlyHandledMessages(t *testing.T) {
	f, s := newS3(), newStore(t)
	f.put("111122223333/a.json", reportA)
	q := &fakeSQS{}
	q.send(`{"Event":"s3:TestEvent"}`)                                        // r0: deleted
	q.send(event("ObjectCreated:Put", bucket, "111122223333/a.json"))         // r1: stored, deleted
	q.send(event("ObjectCreated:Put", "other-bucket", "111122223333/x.json")) // r2: ignored, deleted
	q.send(`garbage`)                                                         // r3: left for the DLQ
	q.send(event("ObjectCreated:Put", bucket, "README.md"))                   // r4: ignored key, deleted
	in := &Ingester{S3: f, Bucket: bucket, Store: s}
	c := &Consumer{SQS: q, QueueURL: "q", In: in, Workers: 2, Wait: -1}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- c.Run(ctx) }()
	waitFor(t, "deletes", func() bool { _, d, _ := q.state(); return len(d) == 4 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	_, d, _ := q.state()
	slices.Sort(d)
	if !slices.Equal(d, []string{"r0", "r1", "r2", "r4"}) {
		t.Fatalf("deleted %v", d)
	}
	if kinds(t, s)["111122223333/a.json"] != store.KindReport {
		t.Fatal("report not stored")
	}
}

func TestConsumerGivesUpAfterFailures(t *testing.T) {
	q := &fakeSQS{failRecv: errors.New("AccessDenied")}
	c := &Consumer{SQS: q, QueueURL: "q", In: &Ingester{}, Wait: -1, MaxFailures: 2}
	if err := c.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("Run = %v", err)
	}
}

func TestDiscover(t *testing.T) {
	mine := "https://sqs/111122223333/" + fleet.EventsQueueName(bucket)
	q := &fakeSQS{tags: map[string]map[string]string{
		"https://sqs/111122223333/bedrock-events-other": {policy.ReportEventsTag: "other"},
		// Other buckets' queues whose tags the app may not read: not listed, or skipped.
		"https://sqs/111122223333/bedrock-events-a": nil,
		mine + "-x": nil,
		mine:        {policy.ReportEventsTag: bucket},
		"https://sqs/111122223333/unrelated-queue": {policy.ReportEventsTag: bucket},
	}}
	got, err := Discover(context.Background(), q, bucket)
	if err != nil || got != mine {
		t.Fatalf("Discover = %q, %v", got, err)
	}
	if got, err := Discover(context.Background(), q, "none"); err != nil || got != "" {
		t.Fatalf("Discover(none) = %q, %v", got, err)
	}
	delete(q.tags, mine)
	if got, err := Discover(context.Background(), q, bucket); err == nil || got != "" {
		t.Fatalf("Discover(unreadable only) = %q, %v; want an error", got, err)
	}
}

func run(t *testing.T, c *Controller) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	return func() { cancel(); <-done }
}

func TestControllerPullsWithoutQueue(t *testing.T) {
	f, s := newS3(), newStore(t)
	f.put("111122223333/a.json", reportA)
	c := &Controller{In: &Ingester{S3: f, Bucket: bucket, Store: s}, PullInterval: 10 * time.Millisecond}
	stop := run(t, c)
	defer stop()
	waitFor(t, "pull", func() bool { st := c.Status(); return st.Mode == ModePull && !st.LastSync.IsZero() && st.Leader })
	if st := c.Status(); st.Reason != "no event queue configured" || !st.NextQueueTry.IsZero() {
		t.Fatalf("status %+v", st)
	}
	f.put("111122223333/b.json", strings.ReplaceAll(reportA, `"a"`, `"b"`))
	waitFor(t, "new report", func() bool { return kinds(t, s)["111122223333/b.json"] == store.KindReport })
}

func TestControllerEventModeFallbackAndRecovery(t *testing.T) {
	f, s := newS3(), newStore(t)
	f.put("111122223333/a.json", reportA)
	queue := "https://sqs/111122223333/" + fleet.EventsQueueName(bucket)
	q := &fakeSQS{tags: map[string]map[string]string{queue: {policy.ReportEventsTag: bucket}}}
	c := &Controller{In: &Ingester{S3: f, Bucket: bucket, Store: s}, SQS: q, Discover: true, Wait: -1, ReceiveRetry: time.Millisecond,
		PullInterval: 10 * time.Millisecond, ResyncInterval: time.Hour, RetryMin: 50 * time.Millisecond, RetryMax: 100 * time.Millisecond}
	stop := run(t, c)
	defer stop()

	// Event mode, with the initial re-sync.
	waitFor(t, "event mode", func() bool {
		st := c.Status()
		return st.Mode == ModeEvent && st.Queue == queue && !st.LastSync.IsZero()
	})
	waitFor(t, "initial sync", func() bool { return kinds(t, s)["111122223333/a.json"] == store.KindReport })
	f.put("111122223333/b.json", strings.ReplaceAll(reportA, `"a"`, `"b"`))
	q.send(event("ObjectCreated:Put", bucket, "111122223333/b.json"))
	waitFor(t, "event handled", func() bool { return kinds(t, s)["111122223333/b.json"] == store.KindReport })

	// The queue fails: pull mode, which still picks up changes.
	q.setFail(errors.New("AccessDenied: not authorized to perform sqs:ReceiveMessage"))
	waitFor(t, "fallback", func() bool {
		st := c.Status()
		return st.Mode == ModePull && strings.Contains(st.Reason, "AccessDenied")
	})
	if st := c.Status(); st.Queue != queue || st.NextQueueTry.IsZero() {
		t.Fatalf("status %+v", st)
	}
	f.put("111122223333/c.json", strings.ReplaceAll(reportA, `"a"`, `"c"`))
	waitFor(t, "pulled", func() bool { return kinds(t, s)["111122223333/c.json"] == store.KindReport })

	// The queue works again: back to event mode at the next retry.
	q.setFail(nil)
	waitFor(t, "recovery", func() bool { return c.Status().Mode == ModeEvent })
	if st := c.Status(); st.Reason != "" {
		t.Fatalf("status %+v", st)
	}
}

func TestControllerProbeFailureFallsBack(t *testing.T) {
	f, s := newS3(), newStore(t)
	q := &fakeSQS{failAttr: errors.New("AWS.SimpleQueueService.NonExistentQueue")}
	c := &Controller{In: &Ingester{S3: f, Bucket: bucket, Store: s}, SQS: q, QueueURL: "https://sqs/q", Wait: -1,
		PullInterval: 10 * time.Millisecond, RetryMin: time.Hour}
	stop := run(t, c)
	defer stop()
	waitFor(t, "pull", func() bool { st := c.Status(); return st.Mode == ModePull && st.Queue == "https://sqs/q" })
	if _, _, recvs := q.state(); recvs != 0 {
		t.Fatalf("received %d times from a queue that failed its probe", recvs)
	}
}

// heldLock is a store whose leader lease is held by another replica for the first tries.
type heldLock struct {
	*store.Store
	held atomic.Int32
}

func (h *heldLock) TryLead(ctx context.Context) (store.Lease, bool, error) {
	if h.held.Add(-1) >= 0 {
		return nil, false, nil
	}
	return h.Store.TryLead(ctx)
}

// TestControllerTakesFreedLeaseSoon covers a rolling update: the old replica still leads when the
// new one starts, and the new one must sync once the lease is free, not a PullInterval later.
func TestControllerTakesFreedLeaseSoon(t *testing.T) {
	f, s := newS3(), &heldLock{Store: newStore(t)}
	s.held.Store(2)
	f.put("111122223333/a.json", reportA)
	c := &Controller{In: &Ingester{S3: f, Bucket: bucket, Store: s}, PullInterval: time.Hour, LeaseRetry: 10 * time.Millisecond}
	stop := run(t, c)
	defer stop()
	waitFor(t, "lead and sync", func() bool { st := c.Status(); return st.Leader && !st.LastSync.IsZero() })
}
