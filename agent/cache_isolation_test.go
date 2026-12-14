package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

type recordingScopedCache struct {
	memory *MemoryCache
	writes []CacheRequest
}

func (cache *recordingScopedCache) Delete(ctx context.Context, request CacheRequest) error {
	return cache.memory.Delete(ctx, request.Key)
}

func (cache *recordingScopedCache) Get(ctx context.Context, request CacheRequest) (CacheRecord, bool, error) {
	return cache.memory.Get(ctx, request.Key)
}

func (cache *recordingScopedCache) Set(ctx context.Context, request CacheRequest, record CacheRecord) error {
	cache.writes = append(cache.writes, request)
	return cache.memory.Set(ctx, request.Key, record)
}

func openCacheClient(t *testing.T, options ServiceClientOptions) *ServiceClient {
	t.Helper()
	client, err := NewServiceClient(options)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

type sharedCacheScenario struct {
	name       string
	initial    []string
	revalidate []string
	validators [3]string
}

func sharedCacheCases() []sharedCacheScenario {
	return []sharedCacheScenario{
		{name: "private-200", initial: []string{"private, max-age=600"}},
		{name: "private-304", initial: []string{"max-age=0"},
			revalidate: []string{"private, max-age=600"}, validators: [3]string{"", `"v1"`, ""}},
		{name: "s-maxage-200", initial: []string{"max-age=600", "s-maxage=0"},
			validators: [3]string{"", `"v1"`, `"v1"`}},
		{name: "s-maxage-304", initial: []string{"max-age=0"},
			revalidate: []string{"max-age=600", "s-maxage=0"}, validators: [3]string{"", `"v1"`, `"v1"`}},
	}
}

func TestAnonymousInspectionHonorsSharedCacheDirectives(t *testing.T) {
	for _, scenario := range sharedCacheCases() {
		t.Run(scenario.name, func(t *testing.T) {
			requests := make(chan string, 3)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				validator := r.Header.Get("If-None-Match")
				requests <- validator
				if len(scenario.revalidate) > 0 && validator != "" {
					w.Header()["Cache-Control"] = scenario.revalidate
					w.WriteHeader(http.StatusNotModified)
					return
				}
				w.Header()["Cache-Control"] = scenario.initial
				w.Header().Set("ETag", `"v1"`)
				w.Header().Set("Content-Type", mediaTypeODP)
				_, _ = w.Write([]byte(transportDocument))
			}))
			defer server.Close()
			cache := &recordingScopedCache{memory: NewMemoryCache()}
			options := ServiceClientOptions{AllowLocalNetwork: true, ScopedCache: cache, ServiceURL: server.URL}
			for index, wantValidator := range scenario.validators {
				client := openCacheClient(t, options)
				got, err := client.Inspect(t.Context())
				if err != nil || got.Freshness == FreshnessFresh {
					t.Fatalf("read %d: inspection = %#v, err = %v", index+1, got, err)
				}
				select {
				case sent := <-requests:
					if sent != wantValidator {
						t.Fatalf("read %d: validator = %q, want %q", index+1, sent, wantValidator)
					}
				default:
					t.Fatalf("read %d did not reach the service", index+1)
				}
			}
			for _, write := range cache.writes {
				if write.Scope != (CacheScope{}) || write.Resource != CacheServiceDocument {
					t.Fatalf("unexpected cache context: %#v", write)
				}
			}
		})
	}
}

func TestServiceDocumentCacheSeparatesDestinationAndFallbackPolicies(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", mediaTypeODP)
		_, _ = w.Write([]byte(transportDocument))
	}))
	defer server.Close()
	options := ServiceClientOptions{ServiceURL: server.URL, Cache: NewMemoryCache(), AllowLocalNetwork: true}
	if got, err := openCacheClient(t, options).Inspect(t.Context()); err != nil || got.Freshness != FreshnessFetched {
		t.Fatalf("initial local read = %#v, err = %v", got, err)
	}
	strict := options
	strict.AllowLocalNetwork = false
	if _, err := openCacheClient(t, strict).Inspect(t.Context()); err == nil {
		t.Fatal("a strict client read an inspection cached by a loopback-enabled client")
	}
	shorter := options
	shorter.CacheFallbacks.ServiceDocument = time.Minute
	if got, err := openCacheClient(t, shorter).Inspect(t.Context()); err != nil || got.Freshness != FreshnessFetched {
		t.Fatalf("different fallback read = %#v, err = %v", got, err)
	}
	if got, err := openCacheClient(t, options).Inspect(t.Context()); err != nil || got.Freshness != FreshnessFresh {
		t.Fatalf("same policy read = %#v, err = %v", got, err)
	}
}

func TestSupportingClientsDoNotShareCacheScopeOrForwardJarCookies(t *testing.T) {
	cache := &recordingScopedCache{memory: NewMemoryCache()}
	schemaURL, err := url.Parse(supportingTarget)
	if err != nil {
		t.Fatal(err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(schemaURL, []*http.Cookie{{Name: "session", Value: "fixture"}})
	fetches := 0
	open := func(title string) *ServiceClient {
		return openCacheClient(t, ServiceClientOptions{
			ScopedCache: cache,
			ServiceURL:  "https://service.example",
			SupportingHTTPClient: &http.Client{Jar: jar, Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				fetches++
				if request.Header.Get("Cookie") != "" {
					t.Error("supporting request forwarded a cookie")
				}
				document, err := json.Marshal(map[string]string{"title": title})
				if err != nil {
					return nil, err
				}
				return jsonResponse(request, string(document), attributeSchemaMediaType), nil
			})},
		})
	}
	for _, expected := range []string{"First", "Second"} {
		client := open(expected)
		for range 2 {
			document, err := fetchSupporting(client)
			if err != nil || document["title"] != expected {
				t.Fatalf("document = %#v, err = %v; want %q", document, err, expected)
			}
		}
	}
	if fetches != 2 || len(cache.writes) != 2 {
		t.Fatalf("fetches = %d, writes = %d", fetches, len(cache.writes))
	}
	first, second := cache.writes[0], cache.writes[1]
	if first.Scope.Partition == "" || second.Scope.Partition == "" || first.Scope == second.Scope || first.Key == second.Key ||
		first.Resource != CacheAttributeSchema || second.Resource != CacheAttributeSchema {
		t.Fatalf("expected distinct scoped schema requests, got %#v and %#v", first, second)
	}
	if len(jar.Cookies(schemaURL)) != 1 {
		t.Fatal("the user's original cookie jar changed")
	}
}

func TestAnonymousSupportingCacheHonorsSharedCacheDirectives(t *testing.T) {
	for _, scenario := range sharedCacheCases() {
		t.Run(scenario.name, func(t *testing.T) {
			cache := NewMemoryCache()
			client := openCacheClient(t, ServiceClientOptions{Cache: cache, ServiceURL: "https://service.example"})
			fetches := 0
			client.supportingClient.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
				fetches++
				validator := request.Header.Get("If-None-Match")
				if want := scenario.validators[fetches-1]; validator != want {
					t.Fatalf("fetch %d: validator = %q, want %q", fetches, validator, want)
				}
				if len(scenario.revalidate) > 0 && validator != "" {
					return notModified(http.Header{"Cache-Control": scenario.revalidate}), nil
				}
				response := jsonResponse(request, supportingBody, attributeSchemaMediaType)
				response.Header["Cache-Control"] = scenario.initial
				response.Header.Set("ETag", `"v1"`)
				return response, nil
			})
			for range 3 {
				if _, err := fetchSupporting(client); err != nil {
					t.Fatal(err)
				}
			}
			if fetches != 3 {
				t.Fatalf("fetches = %d, want 3", fetches)
			}
		})
	}
}

func TestCacheAdapterDistinguishesContinuationTypesAtOneURL(t *testing.T) {
	cache := &recordingScopedCache{memory: NewMemoryCache()}
	fetches := 0
	client := openCacheClient(t, ServiceClientOptions{
		CachePartition: "fixture-account",
		ScopedCache:    cache,
		ServiceURL:     "https://service.example",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			fetches++
			if request.URL.Path != "/odp/next" {
				t.Errorf("unexpected URL: %s", request.URL)
			}
			return jsonResponse(request, `{"odp_version":"1.0","items":[]}`, mediaTypeODP), nil
		})},
		CacheFallbacks: CacheFallbacks{Collection: OfferingFallback, Offering: OfferingFallback},
	})
	for _, err := range client.ContinueListCollectionPages(t.Context(), "/odp/next", ContinuationOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, err := range client.ContinueListOfferingPages(t.Context(), "/odp/next", ContinuationOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if fetches != 2 || len(cache.writes) != 2 {
		t.Fatalf("fetches = %d, writes = %d", fetches, len(cache.writes))
	}
	collection, offering := cache.writes[0], cache.writes[1]
	if collection.Resource != CacheCollectionContinuation || offering.Resource != CacheOfferingContinuation ||
		collection.Key == offering.Key || collection.Scope != offering.Scope || collection.Scope.Partition == "" {
		t.Fatalf("unexpected continuation identities: %#v, %#v", collection, offering)
	}
}
