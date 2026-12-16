package readretry

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestConcurrentReservations(t *testing.T) {
	for _, tc := range []struct {
		delay   string
		allowed int32
	}{{"0", 3}, {"15", 2}} {
		t.Run(tc.delay, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := Operation(t.Context())
				var wg sync.WaitGroup
				var count atomic.Int32
				for range 12 {
					wg.Go(func() {
						retry, err := Wait(Operation(ctx), 429, http.Header{"Retry-After": {tc.delay}})
						if err != nil {
							t.Error(err)
						}
						if retry {
							count.Add(1)
						}
					})
				}
				wg.Wait()
				if count.Load() != tc.allowed {
					t.Fatalf("got %d retries, want %d", count.Load(), tc.allowed)
				}
			})
		})
	}
}

func TestWaitBoundaries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := Operation(t.Context())
		deadline, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		check := func(ctx context.Context, status int, header http.Header, want bool, wantErr error) {
			t.Helper()
			retry, err := Wait(ctx, status, header)
			if retry != want || !errors.Is(err, wantErr) {
				t.Fatalf("status %d, header %v: retry=%t err=%v", status, header, retry, err)
			}
		}
		start := time.Now()
		check(Operation(Disabled(ctx)), 503, nil, false, nil)
		check(ctx, 429, nil, false, nil)
		check(ctx, 503, http.Header{"Retry-After": {"1", "2"}}, false, nil)
		check(ctx, 503, http.Header{"Retry-After": {"-1"}}, false, nil)
		check(ctx, 503, http.Header{"Retry-After": {"60"}}, false, nil)
		check(deadline, 429, http.Header{"Retry-After": {"1"}}, false, nil)
		check(ctx, 429, http.Header{"Retry-After": {start.Add(time.Second).UTC().Format(http.TimeFormat)}}, true, nil)
		if time.Since(start) != time.Second {
			t.Fatal("unexpected HTTP date delay")
		}
		check(ctx, 503, nil, true, nil)
		if elapsed := time.Since(start); elapsed < 1500*time.Millisecond || elapsed >= 2*time.Second {
			t.Fatalf("unexpected backoff: %v", elapsed)
		}
		canceled, cancel := context.WithCancel(ctx)
		defer cancel()
		time.AfterFunc(time.Second, cancel)
		check(canceled, 429, http.Header{"Retry-After": {"5"}}, false, context.Canceled)
		check(canceled, 503, nil, false, context.Canceled)
	})
}
