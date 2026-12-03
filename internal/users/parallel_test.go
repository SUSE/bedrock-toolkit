package users

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestParallel(t *testing.T) {
	var running, peak atomic.Int32
	out := make([]int, 20)
	err := Parallel(len(out), func(i int) error {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		running.Add(-1)
		out[i] = i * i
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range out {
		if v != i*i {
			t.Fatalf("out[%d] = %d, want %d", i, v, i*i)
		}
	}
	if p := peak.Load(); p > observeConcurrency || p < 2 {
		t.Fatalf("peak concurrency %d, want 2..%d", p, observeConcurrency)
	}
}

func TestParallelReturnsLowestIndexError(t *testing.T) {
	err := Parallel(10, func(i int) error {
		if i == 3 || i == 7 {
			return errors.New("fail " + string(rune('0'+i)))
		}
		return nil
	})
	if err == nil || err.Error() != "fail 3" {
		t.Fatalf("got %v, want fail 3", err)
	}
	if err := Parallel(0, func(int) error { t.Fatal("called"); return nil }); err != nil {
		t.Fatal(err)
	}
}
