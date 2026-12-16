// Package readretry bounds retries across all reads in one SDK operation.
package readretry

import (
	"context"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type key struct{}
type budget struct {
	mu      sync.Mutex
	retries int
	waited  time.Duration
}

func Disabled(ctx context.Context) context.Context {
	return context.WithValue(ctx, key{}, (*budget)(nil))
}

// Operation shares one budget with nested calls, including concurrent Service searches.
func Operation(ctx context.Context) context.Context {
	if _, ok := ctx.Value(key{}).(*budget); ok {
		return ctx
	}
	return context.WithValue(ctx, key{}, &budget{})
}

const maximumWait = 30 * time.Second

func Wait(ctx context.Context, status int, header http.Header) (bool, error) {
	b, _ := ctx.Value(key{}).(*budget)
	if b == nil || status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	delay, ok := b.reserve(ctx, status, header.Values("Retry-After"))
	if !ok {
		return false, nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C:
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return true, nil
	}
}

func (b *budget) reserve(ctx context.Context, status int, values []string) (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.retries >= 3 {
		return 0, false
	}
	var delay time.Duration
	switch {
	case len(values) == 0 && status == http.StatusServiceUnavailable:
		base := 250 * time.Millisecond << b.retries
		delay = base + rand.N(base)
	case len(values) == 1:
		value := strings.Trim(values[0], " \t")
		if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
			if seconds > uint64(maximumWait/time.Second) {
				return 0, false
			}
			delay = time.Duration(seconds) * time.Second
		} else if date, err := http.ParseTime(value); err == nil {
			delay = max(0, time.Until(date))
		} else {
			return 0, false
		}
	default:
		return 0, false
	}
	if delay > maximumWait-b.waited {
		return 0, false
	}
	if deadline, ok := ctx.Deadline(); ok && delay >= time.Until(deadline) {
		return 0, false
	}
	b.retries++
	b.waited += delay
	return delay, true
}
