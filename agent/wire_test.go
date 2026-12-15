package agent

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWireRedirectPolicy(t *testing.T) {
	for _, supporting := range []bool{false, true} {
		for _, policy := range []string{"no-store", "private", "no-cache", "max-age=0", "max-age=600", "max-age=1", "max-age=2", "unspecified", "stale-target"} {
			if !supporting && policy == "stale-target" {
				continue
			}
			t.Run(fmt.Sprintf("supporting=%t/%s", supporting, policy), func(t *testing.T) {
				t.Parallel()
				var sources atomic.Int32
				server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("If-None-Match") != "" {
						t.Errorf("unexpected validator at %s", r.URL.Path)
					}
					if r.URL.Path == "/source" {
						if policy != "stale-target" && policy != "unspecified" {
							w.Header().Set("Cache-Control", policy)
						}
						if policy == "max-age=2" {
							w.Header().Set("Age", "2")
						}
						target := "/a"
						if sources.Add(1) > 1 {
							target = "/b"
						}
						http.Redirect(w, r, target, 302)
						return
					}
					w.Header().Set("ETag", `"v1"`)
					w.Header().Set("Cache-Control", "max-age=600")
					if policy == "stale-target" {
						w.Header().Set("Cache-Control", "max-age=0")
					}
					w.Header().Set("Content-Type", mediaTypeODP)
					fmt.Fprintf(w, `{"path":%q}`, r.URL.Path)
				}))
				defer server.Close()
				client := openCacheClient(t, ServiceClientOptions{ServiceURL: server.URL})
				client.client.Transport = server.Client().Transport
				client.supportingClient.Transport = server.Client().Transport
				for i := range 2 {
					if i == 1 && policy == "max-age=1" {
						time.Sleep(1100 * time.Millisecond)
					}
					target := server.URL + "/source"
					var path string
					if supporting {
						doc, err := client.supportingJSON(t.Context(), target, CacheActionRequestSchema, mediaTypeODP, []string{mediaTypeODP}, 1024, 8, 0)
						if err != nil {
							t.Fatal(err)
						}
						path = fmt.Sprint(doc["path"])
					} else {
						data, err := client.requestCatalog(t.Context(), CacheServiceDocument, http.MethodGet, target, nil, 1024, 0, nil)
						if err != nil {
							t.Fatal(err)
						}
						path = strings.TrimPrefix(data.finalURL, server.URL)
					}
					want := "/a"
					if i == 1 && policy != "max-age=600" {
						want = "/b"
					}
					if path != want {
						t.Fatalf("read %d: path %q, want %q", i, path, want)
					}
				}
			})
		}
	}
}

func TestWireHTTPStatus(t *testing.T) {
	for _, status := range []int{401, 402, 429} {
		for _, size := range []int{maximumProblemBytes, maximumProblemBytes + 1} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%d/%d/stream=%t", status, size, stream), func(t *testing.T) {
					var sends atomic.Int32
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						sends.Add(1)
						if !stream {
							w.Header().Set("Content-Length", strconv.Itoa(size))
						}
						w.WriteHeader(status)
						if stream {
							w.(http.Flusher).Flush()
						}
						io.WriteString(w, strings.Repeat("x", size))
					}))
					defer server.Close()
					client := openCacheClient(t, ServiceClientOptions{ServiceURL: server.URL, AllowLocalNetwork: true})
					_, err := client.Inspect(t.Context())
					var failure *RequestError
					if !errors.As(err, &failure) || failure.Status != status || failure.Retryable != (status == 429) || sends.Load() != 1 {
						t.Fatalf("status %d, sends %d, error %v", status, sends.Load(), err)
					}
				})
			}
		}
	}
}

func TestWireOpenAPI(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, size := range []int{maximumOpenAPIBytes, maximumOpenAPIBytes + 1, 9389147} {
			t.Run(fmt.Sprintf("%d/stream=%t", size, stream), func(t *testing.T) {
				var reads atomic.Int32
				server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/schema.json":
						http.Redirect(w, r, "/spec/openapi.json", 302)
					case "/spec/openapi.json":
						reads.Add(1)
						doc := strings.Replace(openAPIDocument, `"paths"`, `"servers":[{"url":"./orders"},{"url":"https://api.example"}],"paths"`, 1)
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set("Cache-Control", "max-age=600")
						if stream {
							w.(http.Flusher).Flush()
						} else {
							w.Header().Set("Content-Length", strconv.Itoa(size))
						}
						io.WriteString(w, doc)
						if stream || size <= maximumOpenAPIBytes {
							io.WriteString(w, strings.Repeat(" ", size-len(doc)))
						}
					default:
						t.Errorf("unexpected invocation %s", r.URL.Path)
					}
				}))
				defer server.Close()
				client, _ := enrichmentClient(t, offeringJSON(`,"actions":[{"authentication":"not-required","id":"api","rel":"invoke","openapi":{"operation_id":"rent","url":"`+server.URL+`/schema.json"}}]`), "", nil)
				client.supportingClient.Transport = server.Client().Transport
				for range 2 {
					action, err := client.ResolveAction(t.Context(), "gpu", "api")
					if size > maximumOpenAPIBytes {
						if !errors.Is(err, ErrResponseLimitExceeded) || action.Operation != nil {
							t.Fatalf("overflow: %v", err)
						}
					} else if err != nil || action.Operation["operationId"] != "rent" || fmt.Sprint(action.OpenAPIDocument["servers"]) != "[map[url:./orders] map[url:https://api.example]]" {
						t.Fatalf("resolution: %v, servers %v", err, action.OpenAPIDocument["servers"])
					}
				}
				want := int32(1)
				if size > maximumOpenAPIBytes {
					want = 2
				}
				if reads.Load() != want {
					t.Fatalf("reads %d, want %d", reads.Load(), want)
				}
			})
		}
	}
}

func TestWireCacheDirectives(t *testing.T) {
	for _, resource := range []CacheResource{CacheServiceDocument, CacheOffering, CacheOfferingSearch, CacheActionRequestSchema} {
		for _, partition := range []string{"", "isolated"} {
			for _, revalidate := range []bool{false, true} {
				if revalidate && resource == CacheOfferingSearch {
					continue
				}
				for _, directive := range []string{"private", "no-store", "s-maxage=600", "vary", "etag"} {
					if !revalidate && (directive == "vary" || directive == "etag") {
						continue
					}
					for _, reverse := range []bool{true, false} {
						if reverse && directive != "private" && directive != "no-store" {
							continue
						}
						t.Run(fmt.Sprintf("%s/%s/%s/304=%t/reverse=%t", resource, partition, directive, revalidate, reverse), func(t *testing.T) {
							checkWireCache(t, resource, partition, directive, revalidate, reverse)
						})
					}
				}
			}
		}
	}
}

func checkWireCache(t *testing.T, resource CacheResource, partition, directive string, revalidate, reverse bool) {
	t.Helper()
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		valid := r.Header.Get("If-None-Match")
		w.Header().Set("Content-Type", mediaTypeODP)
		w.Header().Set("ETag", `"v1"`)
		if revalidate && n == 1 {
			w.Header().Set("Cache-Control", "max-age=0")
		} else {
			fields := []string{directive, "max-age=600"}
			switch directive {
			case "s-maxage=600":
				if resource == CacheOfferingSearch {
					fields = fields[:1]
				} else {
					fields[1] = "max-age=0"
				}
			case "vary":
				w.Header().Set("Vary", "X-Other")
				fields = fields[1:]
			case "etag":
				w.Header().Set("ETag", `"v2"`)
				fields = fields[1:]
			}
			if reverse {
				fields[0], fields[1] = fields[1], fields[0]
			}
			w.Header()["Cache-Control"] = fields
			if revalidate && n == 2 {
				if valid != `"v1"` {
					t.Errorf("missing validator %q", valid)
				}
				w.WriteHeader(304)
				return
			}
		}
		if valid != "" && directive != "s-maxage=600" {
			t.Errorf("retained validator %q", valid)
		}
		io.WriteString(w, transportDocument)
	}))
	defer server.Close()
	options := ServiceClientOptions{ServiceURL: server.URL, CachePartition: partition}
	if partition != "" {
		options.SupportingHTTPClient = server.Client()
	}
	client := openCacheClient(t, options)
	client.client.Transport = server.Client().Transport
	client.supportingClient.Transport = server.Client().Transport
	reads := 2
	if revalidate {
		reads++
	}
	for i := range reads {
		var err error
		switch resource {
		case CacheServiceDocument:
			_, err = client.Inspect(t.Context())
		case CacheOffering:
			_, err = client.requestCatalog(t.Context(), resource, http.MethodGet, server.URL+"/catalog", nil, maximumResourceBytes, OfferingFallback, nil)
		case CacheOfferingSearch:
			_, err = client.requestCatalog(t.Context(), resource, http.MethodPost, server.URL+"/catalog", []byte("{}"), maximumResourceBytes, 0, nil)
		case CacheActionRequestSchema:
			_, err = client.supportingJSON(t.Context(), server.URL+"/schema", resource, mediaTypeODP, []string{mediaTypeODP}, 1024, 8, 0)
		}
		if directive == "etag" && i == 1 {
			if err == nil || !strings.Contains(err.Error(), "does not hold") {
				t.Fatalf("validator: %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if directive == "private" && partition != "" || directive == "s-maxage=600" && partition == "" {
		reads--
	}
	if hits.Load() != int32(reads) {
		t.Fatalf("%d requests, want %d", hits.Load(), reads)
	}
}

func TestWireConcurrentPartitions(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) <= 2 {
			started <- struct{}{}
			<-release
		}
		w.Header().Set("Cache-Control", "private, max-age=600")
		w.Header().Set("Content-Type", mediaTypeODP)
		io.WriteString(w, strings.Replace(transportDocument, "Example", r.Header.Get("X-Account"), 1))
	}))
	defer server.Close()
	cache := NewMemoryCache()
	finished := make(chan struct{}, 2)
	for _, account := range []string{"Alice", "Bob"} {
		transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			r.Header.Set("X-Account", account)
			return server.Client().Transport.RoundTrip(r)
		})
		client := openCacheClient(t, ServiceClientOptions{ServiceURL: server.URL, AllowLocalNetwork: true, Cache: cache, CachePartition: account, HTTPClient: &http.Client{Transport: transport}})
		go func() {
			defer func() { finished <- struct{}{} }()
			for range 2 {
				result, err := client.Inspect(t.Context())
				if err != nil || result.Document.Name != account {
					t.Errorf("account %q got %q: %v", account, result.Document.Name, err)
				}
			}
		}()
	}
	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("partition reads did not overlap")
		}
	}
	close(release)
	<-finished
	<-finished
	if hits.Load() != 2 {
		t.Fatalf("requests %d", hits.Load())
	}
}

func TestWireFailureClassification(t *testing.T) {
	for _, mode := range []string{"malformed", "interrupted", "before-status", "oversized", "rate-limited"} {
		t.Run(mode, func(t *testing.T) {
			var sends atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sends.Add(1)
				w.Header().Set("Content-Type", "application/json")
				switch mode {
				case "before-status":
					panic(http.ErrAbortHandler)
				case "interrupted":
					w.Header().Set("Content-Length", "100")
				case "oversized":
					w.Header().Set("Content-Length", strconv.Itoa(maximumOpenAPIBytes+1))
				case "rate-limited":
					w.Header().Set("Content-Length", strconv.Itoa(maximumOpenAPIBytes+1))
					w.WriteHeader(429)
				}
				io.WriteString(w, "{")
			}))
			defer server.Close()
			client := openCacheClient(t, ServiceClientOptions{ServiceURL: server.URL, SupportingHTTPClient: server.Client()})
			_, _, err := client.resolveOpenAPI(t.Context(), server.URL+"/spec", "rent")
			var failure *RequestError
			if err == nil || sends.Load() != 1 || errors.Is(err, ErrResponseLimitExceeded) != (mode == "oversized") || errors.As(err, &failure) != (mode == "rate-limited") || failure != nil && failure.Status != 429 {
				t.Fatalf("sends %d, error %v", sends.Load(), err)
			}
			if mode == "interrupted" && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("interruption: %v", err)
			}
		})
	}
}

func TestWireRedirectRevalidation(t *testing.T) {
	for _, supporting := range []bool{true, false} {
		for _, status := range []int{301, 302, 303, 307, 308} {
			for _, explicit := range []bool{true, false} {
				t.Run(fmt.Sprintf("supporting=%t/%d/explicit=%t", supporting, status, explicit), func(t *testing.T) {
					var sources, targets atomic.Int32
					server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						body, err := io.ReadAll(r.Body)
						if err != nil {
							t.Error(err)
						}
						wantMethod, wantBody := "GET", ""
						if !supporting && (r.URL.Path == "/search" || status == 307 || status == 308) {
							wantMethod, wantBody = "POST", "{}"
						}
						if r.Method != wantMethod || string(body) != wantBody {
							t.Errorf("%s received %s %q, want %s %q", r.URL.Path, r.Method, body, wantMethod, wantBody)
						}
						if r.URL.Path == "/search" {
							sources.Add(1)
							if r.Header.Get("If-None-Match") != "" {
								t.Error("target validator sent to source")
							}
							if explicit {
								w.Header().Set("Cache-Control", "max-age=600")
							}
							http.Redirect(w, r, "/target", status)
							return
						}
						if r.URL.Path != "/target" {
							t.Errorf("unexpected path %s", r.URL.Path)
						}
						w.Header().Set("Content-Type", mediaTypeODP)
						w.Header().Set("ETag", `"target"`)
						if targets.Add(1) == 1 {
							w.Header().Set("Cache-Control", "max-age=0")
							io.WriteString(w, `{"ok":true}`)
							return
						}
						if r.Method == http.MethodPost {
							if r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Modified-Since") != "" {
								w.WriteHeader(http.StatusPreconditionFailed)
								return
							}
							w.Header().Set("Cache-Control", "max-age=600")
							io.WriteString(w, `{"ok":true}`)
							return
						}
						if r.Header.Get("If-None-Match") != `"target"` {
							t.Error("missing target validator")
						}
						w.Header().Set("Cache-Control", "max-age=600")
						w.WriteHeader(304)
					}))
					defer server.Close()
					client := openCacheClient(t, ServiceClientOptions{ServiceURL: server.URL, HTTPClient: server.Client(), CachePartition: "search", SupportingHTTPClient: server.Client()})
					for range 3 {
						var err error
						if supporting {
							_, err = client.supportingJSON(t.Context(), server.URL+"/search", CacheActionRequestSchema, mediaTypeODP, []string{mediaTypeODP}, 1024, 8, 0)
						} else {
							_, err = client.requestCatalog(t.Context(), CacheOfferingSearch, http.MethodPost, server.URL+"/search", []byte("{}"), 1024, 0, nil)
						}
						if err != nil {
							t.Fatal(err)
						}
					}
					want := int32(3)
					if explicit {
						want = 1
					}
					if sources.Load() != want || targets.Load() != 2 {
						t.Errorf("source requests %d, want %d, target requests %d, want 2", sources.Load(), want, targets.Load())
					}
				})
			}
		}
	}
}

func TestScopedResponseLimits(t *testing.T) {
	client, _ := enrichmentClient(t, offeringJSON(`,"schema":{"url":"{{base}}/schema.json"},"attributes":{"memory":80}`), "", map[string]string{"/schema.json": strings.Repeat("x", maximumAttributeDocumentSize+1)})
	details, err := client.GetOfferingDetails(t.Context(), "gpu")
	if err != nil || len(details.Issues) != 1 || !errors.Is(details.Issues[0].Err, ErrResponseLimitExceeded) {
		t.Fatalf("schema issues %v, err %v", details.Issues, err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", mediaTypeODP)
		if r.URL.Path == "/.well-known/odp" {
			io.WriteString(w, strings.TrimSuffix(transportDocument, "]}")+`,{"authentication":"not-required","name":"search-offerings"}],"search_capabilities":{"filters":{"linked":{"href":"/filters"}}}}`)
			return
		}
		io.WriteString(w, strings.Repeat("x", maximumResourceBytes+1))
	}))
	defer server.Close()
	client = openCacheClient(t, ServiceClientOptions{ServiceURL: server.URL, AllowLocalNetwork: true})
	catalog, err := client.GetOfferingSearchCapabilities(t.Context(), "")
	if err != nil || len(catalog.Issues) != 1 || !errors.Is(catalog.Issues[0].Err, ErrResponseLimitExceeded) {
		t.Fatalf("capability issues %v, err %v", catalog.Issues, err)
	}
}

func TestWireStalePost(t *testing.T) {
	for _, redirect := range []int{0, 307, 308} {
		for _, unexpected304 := range []bool{false, true} {
			t.Run(fmt.Sprintf("redirect=%d/304=%t", redirect, unexpected304), func(t *testing.T) {
				var calls, targets atomic.Int32
				server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					body, err := io.ReadAll(r.Body)
					if err != nil || r.Method != "POST" || string(body) != "{}" {
						t.Errorf("unexpected %s body %q: %v", r.Method, body, err)
					}
					if redirect != 0 && r.URL.Path == "/search" {
						w.Header().Set("Cache-Control", "max-age=600")
						http.Redirect(w, r, "/target", redirect)
						return
					}
					w.Header().Set("Content-Type", mediaTypeODP)
					if targets.Add(1) == 1 {
						w.Header().Set("Cache-Control", "max-age=0")
						w.Header().Set("ETag", `"v"`)
						w.Header().Set("Last-Modified", "Tue, 01 Dec 2026 12:00:00 GMT")
						io.WriteString(w, `{"old":true}`)
						return
					}
					if r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Modified-Since") != "" {
						t.Error("unexpected POST validator")
					}
					if unexpected304 {
						w.WriteHeader(http.StatusNotModified)
						return
					}
					w.Header().Set("Cache-Control", "max-age=600")
					io.WriteString(w, `{"old":false}`)
				}))
				defer server.Close()
				client := openCacheClient(t, ServiceClientOptions{ServiceURL: server.URL, HTTPClient: server.Client(), CachePartition: "search"})
				read := func() (responseData, error) {
					return client.requestCatalog(t.Context(), CacheOfferingSearch, http.MethodPost, server.URL+"/search", []byte("{}"), 1024, 0, nil)
				}
				if _, err := read(); err != nil {
					t.Fatal(err)
				}
				if unexpected304 {
					if result, err := read(); err == nil || len(result.body) != 0 {
						t.Errorf("POST 304 returned %s, %v", result.body, err)
					}
				} else {
					for range 2 {
						if result, err := read(); err != nil || string(result.body) != `{"old":false}` {
							t.Errorf("replacement %s, %v", result.body, err)
						}
					}
				}
				want := int32(2)
				if redirect != 0 {
					want++
				}
				if calls.Load() != want || targets.Load() != 2 {
					t.Errorf("calls %d, targets %d", calls.Load(), targets.Load())
				}
			})
		}
	}
}
