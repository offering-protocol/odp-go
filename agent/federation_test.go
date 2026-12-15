package agent_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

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
					return response(200, documentJSON(ops...), nil, service.MediaType), nil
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
