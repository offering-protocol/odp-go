package agent_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	odp "github.com/offering-protocol/odp-go"
	"github.com/offering-protocol/odp-go/agent"
	"github.com/offering-protocol/odp-go/directory"
	"github.com/offering-protocol/odp-go/service"
)

// oneService is a directory holding a single Service, so a federated search has one place to go.
const oneService = `{"items":[
  {"description":"Catalog","indexed_at":"2026-08-02T00:00:00Z","language":"en","localizations":["en"],"name":"Example","operations":[{"authentication":"not-required","name":"get-offering"},{"authentication":"not-required","name":"list-collection-offerings"},{"authentication":"not-required","name":"list-collections"},{"authentication":"not-required","name":"list-offerings"}],"service_origin":"https://catalog.example"}
]}`

func oneServiceDirectory(t *testing.T) *directory.Client {
	t.Helper()
	client, err := directory.New(directory.Options{
		Environment: directory.Sandbox,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return response(http.StatusOK, oneService, nil, "application/json"), nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestAFederatedSearchNarrowedToACollectionListsThatCollection(t *testing.T) {
	// Nothing in the request needs a search operation, so the Agent lists rather than searches, and
	// a named Collection makes that a listing of its members.
	var listed string
	serviceTransport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path == "/.well-known/odp" {
			return response(http.StatusOK, documentJSON("get-offering", "list-collection-offerings", "list-collections", "list-offerings"), nil, service.MediaType), nil
		}
		listed = request.URL.Path
		return response(http.StatusOK, `{"odp_version":"1.0","items":[{"id":"gpu","name":"GPU"}]}`, nil, service.MediaType), nil
	})
	agentClient, err := agent.New(agent.AgentOptions{
		Directory: oneServiceDirectory(t),
		ServiceClient: func(_ context.Context, found directory.Service) (*agent.ServiceClient, error) {
			return agent.NewServiceClient(agent.ServiceClientOptions{
				HTTPClient: &http.Client{Transport: serviceTransport}, ServiceURL: found.ServiceOrigin,
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	events := 0
	for event, err := range agentClient.SearchOfferingsAcrossServices(t.Context(), agent.FederatedSearchRequest{
		Offerings: agent.OfferingSearchOptions{CollectionID: "compute"},
	}) {
		if err != nil {
			t.Fatal(err)
		}
		events++
		_ = event
	}
	if events != 1 || listed != "/odp/collections/compute/offerings" {
		t.Fatalf("events = %d, listed = %q", events, listed)
	}
}

func TestAFederatedSearchStopsWhenItsCallerDoes(t *testing.T) {
	serviceTransport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path == "/.well-known/odp" {
			return response(http.StatusOK, documentJSON("get-offering", "list-offerings"), nil, service.MediaType), nil
		}
		return response(http.StatusOK, `{"odp_version":"1.0","items":[{"id":"gpu","name":"GPU"}]}`, nil, service.MediaType), nil
	})
	agentClient, err := agent.New(agent.AgentOptions{
		Directory: oneServiceDirectory(t),
		ServiceClient: func(_ context.Context, found directory.Service) (*agent.ServiceClient, error) {
			return agent.NewServiceClient(agent.ServiceClientOptions{
				HTTPClient: &http.Client{Transport: serviceTransport}, ServiceURL: found.ServiceOrigin,
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// A context already cancelled reaches the collector before any Service result does, so the
	// traversal reports the cancellation rather than waiting on work that will never land.
	for _, err := range agentClient.SearchOfferingsAcrossServices(ctx, agent.FederatedSearchRequest{}) {
		if err == nil {
			continue
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		return
	}
}

func TestAFederatedSearchBuildsItsOwnServiceClients(t *testing.T) {
	// Without a factory the Agent makes a client per Service itself, which is the path a caller
	// that supplies only a directory takes.
	agentClient, err := agent.New(agent.AgentOptions{Directory: oneServiceDirectory(t)})
	if err != nil {
		t.Fatal(err)
	}
	for event, err := range agentClient.SearchOfferingsAcrossServices(t.Context(), agent.FederatedSearchRequest{MaxServices: 1}) {
		// The Service does not exist, so the event is an issue rather than an Offering; what is
		// under test is that a client was built for it at all.
		if err != nil {
			t.Fatal(err)
		}
		if event.Type != agent.DiscoveryIssue {
			t.Fatalf("event = %#v", event)
		}
		return
	}
}

func TestAnOperationTheServiceDoesNotAdvertiseIsNotAttempted(t *testing.T) {
	transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path == "/.well-known/odp" {
			return response(http.StatusOK, documentJSON("get-offering", "list-offerings"), nil, service.MediaType), nil
		}
		t.Errorf("an unadvertised operation was requested at %s", request.URL.Path)
		return response(http.StatusOK, `{"odp_version":"1.0","items":[]}`, nil, service.MediaType), nil
	})
	client, err := agent.NewServiceClient(agent.ServiceClientOptions{
		CachePartition: "unadvertised", HTTPClient: &http.Client{Transport: transport}, ServiceURL: "https://service.example",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for name, drain := range map[string]func() error{
		"a Collection listing": func() error { _, err := collect(client.ListCollections(ctx, agent.ListOptions{})); return err },
		"a Collection search": func() error {
			_, err := collect(client.SearchCollections(ctx, agent.CollectionSearchOptions{Query: "x"}))
			return err
		},
		"an Offering search": func() error {
			_, err := collect(client.SearchOfferings(ctx, agent.OfferingSearchOptions{Query: "x"}))
			return err
		},
		"Collection members": func() error {
			_, err := collect(client.ListCollectionOfferings(ctx, "compute", agent.ListOptions{}))
			return err
		},
	} {
		if err := drain(); !errors.Is(err, agent.ErrUnsupportedOperation) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestAServiceDocumentThatCannotBeReadStopsEverything(t *testing.T) {
	client, err := agent.NewServiceClient(agent.ServiceClientOptions{
		CachePartition: "broken",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return response(http.StatusServiceUnavailable,
				`{"code":"UNAVAILABLE","status":503,"title":"Unavailable","type":"about:blank"}`, nil, service.ProblemMediaType), nil
		})},
		ServiceURL: "https://service.example",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for name, drain := range map[string]func() error{
		"a Collection listing": func() error { _, err := collect(client.ListCollections(ctx, agent.ListOptions{})); return err },
		"an Offering listing":  func() error { _, err := collect(client.ListOfferings(ctx, agent.ListOptions{})); return err },
		"search capabilities":  func() error { _, err := client.GetOfferingSearchCapabilities(ctx, ""); return err },
		"Offering details":     func() error { _, err := client.GetOfferingDetails(ctx, "gpu"); return err },
	} {
		if err := drain(); err == nil || !strings.Contains(err.Error(), "Service Unavailable") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestFederatedRefinementsStayWithTheirService(t *testing.T) {
	entry := strings.TrimSuffix(strings.TrimPrefix(oneService, `{"items":[`), `]}`)
	var services []string
	for _, name := range []string{"red", "available", "empty", "incompatible"} {
		services = append(services, strings.Replace(entry, "catalog.example", name+".example", 1))
	}
	client, err := agent.New(agent.AgentOptions{
		DirectoryHTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return response(200, `{"items":[`+strings.Join(services, ",")+`]}`, nil, "application/json"), nil
		})},
		ServiceClient: func(_ context.Context, found directory.Service) (*agent.ServiceClient, error) {
			return agent.NewServiceClient(agent.ServiceClientOptions{ServiceURL: found.ServiceOrigin, HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/.well-known/odp" {
					ops := []string{"get-offering", "list-offerings"}
					if r.URL.Host != "incompatible.example" {
						ops = append(ops, "search-offerings")
					}
					document := documentJSON(ops...)
					if r.URL.Host != "incompatible.example" {
						caps := refinableFilters("kind")
						if r.URL.Host == "available.example" {
							caps.Filters.Inline[0].Type = odp.FilterBoolean
						}
						document = withCapabilities(document, caps)
					}
					return response(200, document, nil, service.MediaType), nil
				}
				body := `{"odp_version":"1.0","items":[]}`
				switch r.URL.Host {
				case "red.example":
					if r.Method == "POST" {
						body = `{"odp_version":"1.0","items":[{"id":"one","name":"One"}],"next":"/opaque?token=A%2FB","refinements":[{"filter_id":"kind","values":[{"value":"red","count":17}]}]}`
					} else if r.URL.RequestURI() == "/opaque?token=A%2FB" {
						body = `{"odp_version":"1.0","items":[{"id":"two","name":"Two"},{"id":"three","name":"Three"}],"next":"/unexpected"}`
					} else {
						t.Errorf("unexpected continuation %s", r.URL)
					}
				case "available.example":
					body = `{"odp_version":"1.0","items":[],"refinements":[{"filter_id":"kind","values":[{"value":true,"count":9,"count_relation":"lower_bound"}]}]}`
				case "incompatible.example":
					t.Error("attempted unsupported search")
				}
				return response(200, body, nil, service.MediaType), nil
			})}})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	request := agent.FederatedSearchRequest{MaxOfferingsPerService: 2, Offerings: agent.OfferingSearchOptions{Query: "gpu", Refinements: []string{"kind"}}}
	results, err := collect(client.SearchOfferingResultsAcrossServices(t.Context(), request))
	if err != nil || len(results) != 4 {
		t.Fatalf("results %v, err %v", results, err)
	}
	for i, want := range []struct {
		origin   string
		value    any
		count    int
		relation string
	}{
		{"https://red.example", "red", 17, ""}, {"https://available.example", true, 9, "lower_bound"},
	} {
		result := results[i]
		if result.Err != nil || result.Service.ServiceOrigin != want.origin || len(result.Refinements) != 1 || result.Refinements[0].FilterID != "kind" || len(result.Refinements[0].Values) != 1 {
			t.Fatalf("result %d: %+v", i, result)
		}
		bucket := result.Refinements[0].Values[0]
		if bucket.Value != want.value || bucket.Count != want.count || bucket.CountRelation != want.relation {
			t.Fatalf("bucket %+v", bucket)
		}
	}
	if len(results[0].Offerings) != 2 || results[0].Offerings[1].ID != "two" || len(results[1].Offerings) != 0 {
		t.Fatalf("offerings %+v", results)
	}
	if results[2].Service.ServiceOrigin != "https://empty.example" || results[2].Err != nil || len(results[2].Offerings)+len(results[2].Refinements) != 0 {
		t.Fatalf("empty %+v", results[2])
	}
	if results[3].Service.ServiceOrigin != "https://incompatible.example" || !errors.Is(results[3].Err, agent.ErrUnsupportedOperation) {
		t.Fatalf("issue %+v", results[3])
	}
	events, err := collect(client.SearchOfferingsAcrossServices(t.Context(), request))
	if err != nil || len(events) != 3 || events[0].Type != agent.DiscoveryOffering || events[1].Type != agent.DiscoveryOffering || events[2].Type != agent.DiscoveryIssue || events[2].Service.ServiceOrigin != results[3].Service.ServiceOrigin {
		t.Fatalf("events %v, err %v", events, err)
	}
}

func TestAggregateResponseLimits(t *testing.T) {
	oversized := strings.Repeat("x", 524_289)
	client := stubService(t, func(*http.Request) string { return oversized })
	if _, err := client.GetOfferingDetails(t.Context(), "gpu"); !errors.Is(err, agent.ErrResponseLimitExceeded) {
		t.Fatalf("details: %v", err)
	}
	if _, err := client.ResolveAction(t.Context(), "gpu", "buy"); !errors.Is(err, agent.ErrResponseLimitExceeded) {
		t.Fatalf("action: %v", err)
	}
	discovery, err := agent.New(agent.AgentOptions{Directory: oneServiceDirectory(t), ServiceClient: func(context.Context, directory.Service) (*agent.ServiceClient, error) { return client, nil }})
	if err != nil {
		t.Fatal(err)
	}
	req := agent.FederatedSearchRequest{Offerings: agent.OfferingSearchOptions{Query: "gpu"}}
	results, err := collect(discovery.SearchOfferingResultsAcrossServices(t.Context(), req))
	if err != nil || len(results) != 1 || !errors.Is(results[0].Err, agent.ErrResponseLimitExceeded) {
		t.Fatalf("results %v, error %v", results, err)
	}
	events, err := collect(discovery.SearchOfferingsAcrossServices(t.Context(), req))
	if err != nil || len(events) != 1 || !errors.Is(events[0].Err, agent.ErrResponseLimitExceeded) {
		t.Fatalf("events %v, error %v", events, err)
	}
	discovery, err = agent.New(agent.AgentOptions{DirectoryHTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return response(200, oversized, nil, "application/json"), nil
	})}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collect(discovery.SearchOfferingResultsAcrossServices(t.Context(), req)); !errors.Is(err, directory.ErrResponseLimitExceeded) {
		t.Fatalf("directory: %v", err)
	}
}

func TestFederatedPartialPages(t *testing.T) {
	for _, mode := range []string{"browse", "collection", "search"} {
		for _, scenario := range []string{"429", "invalid", "first", "cap", "cancel"} {
			t.Run(mode+"/"+scenario, func(t *testing.T) {
				for _, flat := range []bool{false, true} {
					checkPartialPages(t, mode, scenario, flat)
				}
			})
		}
	}
}

func checkPartialPages(t *testing.T, mode, scenario string, flat bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entry := strings.TrimSuffix(strings.TrimPrefix(oneService, `{"items":[`), `]}`)
	services := `{"items":[` + entry + "," + strings.Replace(entry, "catalog.example", "other.example", 1) + `]}`
	var initial, next atomic.Int32
	client, err := agent.New(agent.AgentOptions{
		DirectoryHTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return response(200, services, nil, "application/json"), nil
		})},
		ServiceClient: func(_ context.Context, found directory.Service) (*agent.ServiceClient, error) {
			return agent.NewServiceClient(agent.ServiceClientOptions{ServiceURL: found.ServiceOrigin, HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/.well-known/odp" {
					return response(200, withCapabilities(documentJSON("get-offering", "list-offerings", "search-offerings", "list-collections", "list-collection-offerings"), refinableFilters("kind")), nil, service.MediaType), nil
				}
				if r.URL.Host == "other.example" {
					return response(200, `{"odp_version":"1.0","items":[{"id":"other","name":"Other"}]}`, nil, service.MediaType), nil
				}
				if r.URL.Path == "/next" {
					next.Add(1)
					if scenario == "cancel" {
						cancel()
						return nil, ctx.Err()
					}
					if scenario == "invalid" {
						return response(200, `{"odp_version":"1.0","items":[{"id":"bad","name":"Bad"},{}]}`, nil, service.MediaType), nil
					}
					return response(429, "", http.Header{"Retry-After": {"60"}}, service.ProblemMediaType), nil
				}
				initial.Add(1)
				if scenario == "first" {
					return response(429, "", http.Header{"Retry-After": {"60"}}, service.ProblemMediaType), nil
				}
				var items []string
				for i := range 10 {
					items = append(items, fmt.Sprintf(`{"id":"item%d","name":"Plant"}`, i))
				}
				groups := ""
				if mode == "search" {
					groups = `,"refinements":[{"filter_id":"kind","values":[{"value":"red","count":17}]}]`
				}
				return response(200, `{"odp_version":"1.0","items":[`+strings.Join(items, ",")+`],"next":"/next"`+groups+`}`, nil, service.MediaType), nil
			})}})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	request := agent.FederatedSearchRequest{MaxOfferingsPerService: 11}
	if mode == "search" {
		request.Offerings = agent.OfferingSearchOptions{Query: "plant", Refinements: []string{"kind"}}
	}
	if mode == "collection" {
		request.Offerings.CollectionID = "plants"
	}
	count, wantNext := 10, int32(1)
	if scenario == "first" {
		count, wantNext = 0, 0
	}
	if scenario == "cap" {
		request.MaxOfferingsPerService = 10
		wantNext = 0
	}
	var issue error
	if flat {
		events, err := collect(client.SearchOfferingsAcrossServices(ctx, request))
		if scenario == "cancel" {
			if !errors.Is(err, context.Canceled) || len(events) != 0 {
				t.Fatalf("cancel: %v %v", events, err)
			}
		} else {
			n := count + 1
			if scenario != "cap" {
				n++
			}
			if err != nil || len(events) != n || events[n-1].Offering == nil || events[n-1].Offering.ID != "other" {
				t.Fatalf("events: %+v %v", events, err)
			}
			for i := range count {
				if events[i].Offering == nil || events[i].Offering.ID != fmt.Sprintf("item%d", i) {
					t.Fatalf("event %d: %+v", i, events[i])
				}
			}
			if scenario != "cap" {
				if events[count].Type != agent.DiscoveryIssue || events[count].Service.ServiceOrigin != "https://catalog.example" {
					t.Fatal(events[count])
				}
				issue = events[count].Err
			}
		}
	} else {
		results, err := collect(client.SearchOfferingResultsAcrossServices(ctx, request))
		if scenario == "cancel" {
			if !errors.Is(err, context.Canceled) || len(results) != 0 {
				t.Fatalf("cancel: %v %v", results, err)
			}
		} else {
			if err != nil || len(results) != 2 || len(results[0].Offerings) != count || results[1].Err != nil || len(results[1].Offerings) != 1 || results[1].Offerings[0].ID != "other" {
				t.Fatalf("results: %+v %v", results, err)
			}
			if mode == "search" && count > 0 {
				groups := results[0].Refinements
				if len(groups) != 1 || groups[0].Values[0].Count != 17 {
					t.Fatal(groups)
				}
			} else if len(results[0].Refinements) != 0 {
				t.Fatal(results[0])
			}
			issue = results[0].Err
		}
	}
	if initial.Load() != 1 || next.Load() != wantNext {
		t.Fatalf("initial %d next %d", initial.Load(), next.Load())
	}
	switch scenario {
	case "429", "first":
		var httpErr *agent.RequestError
		if !errors.As(issue, &httpErr) || httpErr.Status != 429 {
			t.Fatalf("issue %v", issue)
		}
	case "invalid":
		if issue == nil {
			t.Fatal("missing issue")
		}
	default:
		if issue != nil {
			t.Fatal(issue)
		}
	}
}
