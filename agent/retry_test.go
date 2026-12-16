package agent_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	odp "github.com/offering-protocol/odp-go"
	"github.com/offering-protocol/odp-go/agent"
	"github.com/offering-protocol/odp-go/service"
)

func readClient(t *testing.T, transport roundTripFunc) *agent.ServiceClient {
	t.Helper()
	c, err := agent.NewServiceClient(agent.ServiceClientOptions{ServiceURL: "https://catalog.example", HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestReadRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		delay  string
		calls  int
		wait   time.Duration
	}{
		{"exhausted", 429, "1", 4, 3 * time.Second},
		{"wait limit", 503, "15", 3, 30 * time.Second},
		{"exact limit", 429, "30", 2, 30 * time.Second},
		{"too long", 429, "60", 1, 0},
		{"bad delay", 503, "-1", 1, 0},
		{"empty", 503, "", 1, 0},
		{"overflow", 503, "18446744073709551616", 1, 0},
		{"missing", 429, "absent", 1, 0},
		{"expired", 410, "1", 1, 0},
		{"other server error", 500, "1", 1, 0},
		{"disabled", 503, "1", 1, 0},
		{"deadline", 429, "2", 1, 0},
		{"cancel", 503, "5", 1, time.Second},
		{"date", 503, "date", 4, 2 * time.Second},
		{"backoff", 503, "absent", 4, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				switch tc.name {
				case "disabled":
					ctx = odp.WithoutReadRetries(ctx)
				case "deadline":
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Second)
					defer cancel()
				case "cancel":
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					defer cancel()
					time.AfterFunc(time.Second, cancel)
				}
				header := http.Header{}
				if tc.delay == "date" {
					header.Set("Retry-After", time.Now().Add(2*time.Second).UTC().Format(http.TimeFormat))
				} else if tc.delay != "absent" {
					header.Set("Retry-After", tc.delay)
				}
				calls := 0
				client := readClient(t, func(*http.Request) (*http.Response, error) {
					calls++
					return response(tc.status, "", header, service.ProblemMediaType), nil
				})
				start := time.Now()
				_, err := client.Inspect(ctx)
				elapsed := time.Since(start)
				if calls != tc.calls {
					t.Fatalf("calls=%d, error=%v", calls, err)
				}
				if tc.name == "backoff" {
					if elapsed < 1750*time.Millisecond || elapsed >= 3500*time.Millisecond {
						t.Fatalf("backoff=%v", elapsed)
					}
				} else if elapsed != tc.wait {
					t.Fatalf("wait=%v", elapsed)
				}
				if tc.name == "cancel" {
					if !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
					return
				}
				var failure *agent.RequestError
				if !errors.As(err, &failure) || failure.Status != tc.status || failure.Header.Get("Retry-After") != header.Get("Retry-After") {
					t.Fatalf("error=%v", err)
				}
			})
		})
	}
}

func TestSearchRetriesOnlyFailedRead(t *testing.T) {
	var posts, next, documents int
	var payload string
	client := readClient(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/.well-known/odp":
			documents++
			return response(200, documentJSON("get-offering", "list-offerings", "search-offerings"), nil, service.MediaType), nil
		case "/next":
			next++
			if next <= 2 {
				return response(503, "", http.Header{"Retry-After": {"0"}}, service.ProblemMediaType), nil
			}
			return response(200, `{"odp_version":"1.0","items":[{"id":"second","name":"Second"}]}`, nil, service.MediaType), nil
		default:
			posts++
			data, err := io.ReadAll(r.Body)
			if err != nil || r.Method != "POST" || len(data) == 0 {
				t.Fatal("invalid search")
			}
			if posts == 1 {
				payload = string(data)
				return response(429, "", http.Header{"Retry-After": {"0"}}, service.ProblemMediaType), nil
			}
			if string(data) != payload {
				t.Fatal("body changed")
			}
			return response(200, `{"odp_version":"1.0","items":[{"id":"first","name":"First"}],"next":"/next"}`, nil, service.MediaType), nil
		}
	})
	items, err := collect(client.SearchOfferings(t.Context(), agent.OfferingSearchOptions{Query: "plant"}))
	if err != nil || len(items) != 2 || items[0].ID != "first" || items[1].ID != "second" || documents != 1 || posts != 2 || next != 3 {
		t.Fatalf("items=%v error=%v documents=%d posts=%d next=%d", items, err, documents, posts, next)
	}
}
