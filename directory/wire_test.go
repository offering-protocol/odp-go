package directory

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWireResponseLimits(t *testing.T) {
	for _, status := range []int{200, 401, 402, 429} {
		for _, stream := range []bool{false, true} {
			for _, size := range []int{maximumResponseBytes, maximumResponseBytes + 1} {
				t.Run(fmt.Sprintf("%d/%d/stream=%t", status, size, stream), func(t *testing.T) {
					var sends atomic.Int32
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						sends.Add(1)
						w.Header().Set("Content-Type", "application/json")
						if !stream {
							w.Header().Set("Content-Length", strconv.Itoa(size))
						}
						w.WriteHeader(status)
						if stream {
							w.(http.Flusher).Flush()
						}
						io.WriteString(w, "{}"+strings.Repeat(" ", size-2))
					}))
					defer server.Close()
					target, err := url.Parse(server.URL)
					if err != nil {
						t.Fatal(err)
					}
					client, err := New(Options{HTTPClient: server.Client()})
					if err != nil {
						t.Fatal(err)
					}
					_, err = client.requestJSON(t.Context(), http.MethodGet, target, nil)
					if sends.Load() != 1 {
						t.Fatalf("%d sends", sends.Load())
					}
					if status != 200 {
						var failure *RequestError
						if !errors.As(err, &failure) || failure.Status != status || failure.Retryable != (status == 429) {
							t.Fatalf("status %d: %v", status, err)
						}
					} else if (size > maximumResponseBytes && !errors.Is(err, ErrResponseLimitExceeded)) || (size == maximumResponseBytes && err != nil) {
						t.Fatalf("size %d: %v", size, err)
					}
				})
			}
		}
	}
}
