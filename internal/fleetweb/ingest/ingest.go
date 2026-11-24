package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
)

// Store is what ingest writes to.
type Store interface {
	Upsert(ctx context.Context, o store.Object) (bool, error)
	Delete(ctx context.Context, key string, seenGone time.Time) (bool, error)
	Index(ctx context.Context) (map[string]store.Stored, error)
	TryLead(ctx context.Context) (store.Lease, bool, error)
}

// Ingester copies objects of the bucket to the store.
type Ingester struct {
	S3     fleet.Reader
	Bucket string
	Store  Store
	// Workers bounds the objects fetched at once (default 8).
	Workers int
	// OnChange is called after a write changed the store.
	OnChange func()
}

func (in *Ingester) workers() int {
	if in.Workers > 0 {
		return in.Workers
	}
	return 8
}

func (in *Ingester) changed() {
	if in.OnChange != nil {
		in.OnChange()
	}
}

// Fetch reads the object at key as it is now and stores it, or deletes it from the store when it's
// gone. Keys the app doesn't read are ignored. Replays are harmless.
func (in *Ingester) Fetch(ctx context.Context, key string) (bool, error) {
	ch, err := in.fetch(ctx, key)
	if ch {
		in.changed()
	}
	return ch, err
}

func (in *Ingester) fetch(ctx context.Context, key string) (bool, error) {
	kind, month, ok := Classify(key)
	if !ok {
		return false, nil
	}
	seen := time.Now()
	g, err := in.S3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(in.Bucket), Key: aws.String(key)})
	if awsx.IsNotFound(err) {
		return in.Store.Delete(ctx, key, seen)
	}
	if err != nil {
		return false, fmt.Errorf("reading s3://%s/%s: %w", in.Bucket, key, err)
	}
	body, err := io.ReadAll(io.LimitReader(g.Body, MaxObjectSize+1))
	_ = g.Body.Close()
	if err != nil {
		return false, fmt.Errorf("reading s3://%s/%s: %w", in.Bucket, key, err)
	}
	o := store.Object{Key: key, Kind: kind, Month: month, ETag: aws.ToString(g.ETag), VersionID: aws.ToString(g.VersionId),
		LastModified: aws.ToTime(g.LastModified), Body: body}
	if o.LastModified.IsZero() {
		o.LastModified = seen
	}
	if len(body) > MaxObjectSize {
		err = fmt.Errorf("larger than %d MiB", MaxObjectSize>>20)
	} else {
		err = Check(key, kind, body)
	}
	if err != nil {
		o.Kind, o.Month, o.Body = store.KindInvalid, "", []byte(err.Error())
	}
	return in.Store.Upsert(ctx, o)
}

// SyncResult counts what a sync did.
type SyncResult struct {
	Listed, Fetched, Deleted, Failed int
}

// Sync lists the bucket and stores what changed since the store last saw it: new and changed
// objects (by ETag) are fetched, objects no longer listed are deleted. An object that can't be
// read is counted and its error returned, but doesn't stop the others.
func (in *Ingester) Sync(ctx context.Context) (SyncResult, error) {
	var res SyncResult
	start := time.Now()
	listed := map[string]string{}
	var token *string
	for {
		l, err := in.S3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(in.Bucket), ContinuationToken: token})
		if err != nil {
			return res, fmt.Errorf("listing s3://%s: %w", in.Bucket, err)
		}
		for _, o := range l.Contents {
			if k := aws.ToString(o.Key); isIngested(k) {
				listed[k] = aws.ToString(o.ETag)
			}
		}
		if !aws.ToBool(l.IsTruncated) {
			break
		}
		token = l.NextContinuationToken
	}
	res.Listed = len(listed)
	have, err := in.Store.Index(ctx)
	if err != nil {
		return res, err
	}
	var todo []string
	for k, etag := range listed {
		if s, ok := have[k]; !ok || s.ETag != etag {
			todo = append(todo, k)
		}
	}

	var mu sync.Mutex
	var errs []error
	changed := false
	sem := make(chan struct{}, in.workers())
	var wg sync.WaitGroup
	for _, k := range todo {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return res, ctx.Err()
		}
		wg.Go(func() {
			defer func() { <-sem }()
			ch, err := in.fetch(ctx, k)
			mu.Lock()
			defer mu.Unlock()
			res.Fetched++
			changed = changed || ch
			if err != nil {
				res.Failed++
				if len(errs) < 5 {
					errs = append(errs, err)
				}
			}
		})
	}
	wg.Wait()
	for k := range have {
		if _, ok := listed[k]; ok {
			continue
		}
		ch, err := in.Store.Delete(ctx, k, start)
		if err != nil {
			res.Failed++
			errs = append(errs, err)
			continue
		}
		if ch {
			res.Deleted++
			changed = true
		}
	}
	if changed {
		in.changed()
	}
	return res, errors.Join(errs...)
}

func isIngested(key string) bool {
	_, _, ok := Classify(key)
	return ok
}
