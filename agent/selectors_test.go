package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	odp "github.com/offering-protocol/odp-go"
	"github.com/offering-protocol/odp-go/agent"
	"github.com/offering-protocol/odp-go/directory"
	"github.com/offering-protocol/odp-go/service"
)

func TestScopedSearchSelectors(t *testing.T) {
	for _, tc := range []struct {
		source, id, operator, value, sort, refine string
		valid                                     bool
	}{
		{"complete", "readonly", "eq", "true", "recent", "color", true},
		{"complete", "color", "eq", `"red"`, "", "", true},
		{"complete", "other", "eq", "true", "", "", false},
		{"complete", "readonly", "eq", "true", "other", "", false},
		{"complete", "readonly", "eq", "true", "", "other", false},
		{"filters", "readonly", "eq", `"yes"`, "", "", false},
		{"filters", "readonly", "exists", "true", "", "", false},
		{"filters", "readonly", "eq", "true", "", "readonly", false},
		{"filters", "unknown", "eq", "true", "", "unknown", true},
		{"filters", "readonly", "eq", "true", "unknown", "", false},
		{"sorts", "unknown", "eq", "true", "", "", false},
		{"sorts", "readonly", "eq", "true", "unknown", "", true},
		{"unsupported", "readonly", "eq", `"yes"`, "", "", false},
		{"unsupported", "unknown", "eq", "true", "unknown", "unknown", true},
	} {
		t.Run(tc.source+"/"+tc.id, func(t *testing.T) {
			caps := refinableFilters("readonly")
			caps.Filters.Inline[0].Refinable = false
			caps.Filters.Inline[0].Type = odp.FilterBoolean
			caps.Sorts = &odp.SortCapabilitySource{Inline: []odp.SortDefinition{{ID: "recent", Title: "Recent", Description: "Recent", Keys: []odp.SortKey{{FilterID: "readonly", Direction: odp.SortAscending, Missing: odp.MissingLast}}}}}
			ops := []string{"get-offering", "list-offerings", "search-offerings", "list-collections", "list-collection-offerings"}
			if tc.source != "unsupported" {
				ops = append(ops, "get-collection")
			}
			local := refinableFilters("color")
			link := &odp.CapabilityLink{Href: "/definitions"}
			switch tc.source {
			case "filters":
				local.Filters = &odp.FilterCapabilitySource{Linked: link}
			case "sorts":
				local.Sorts = &odp.SortCapabilitySource{Linked: link}
			}
			posts, collections, linked := 0, 0, 0
			client := readClient(t, func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/.well-known/odp":
					return response(200, withCapabilities(documentJSON(ops...), caps), nil, service.MediaType), nil
				case "/odp/collections/plants":
					collections++
					return response(200, withCapabilities(`{"odp_version":"1.0","id":"plants","name":"Plants"}`, local), nil, service.MediaType), nil
				case "/definitions":
					linked++
					return response(404, "", nil, service.ProblemMediaType), nil
				default:
					posts++
					var body odp.OfferingSearchRequest
					if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&body) != nil || body.CollectionID != "plants" || !body.IncludeDescendants || body.Sort != tc.sort || len(body.Filters) != 1 || body.Filters[0].ID != tc.id {
						t.Fatalf("unexpected search %v %v", r.URL, body)
					}
					return response(200, `{"odp_version":"1.0","items":[]}`, nil, service.MediaType), nil
				}
			})
			options := agent.OfferingSearchOptions{CollectionID: "plants", IncludeDescendants: true, Sort: tc.sort, Filters: []odp.FilterExpression{{ID: tc.id, Operator: odp.FilterOperator(tc.operator), Value: json.RawMessage(tc.value)}}}
			if tc.refine != "" {
				options.Refinements = []string{tc.refine}
			}
			_, err := collect(client.SearchOfferings(t.Context(), options))
			var invalid *odp.ValidationError
			if tc.valid && (err != nil || posts != 1) || !tc.valid && (!errors.As(err, &invalid) || invalid.DocumentType != "Offering search request" || posts != 0) {
				t.Fatalf("posts=%d err=%#v", posts, err)
			}
			if tc.source == "unsupported" && collections != 0 || tc.source != "unsupported" && collections != 1 || (tc.source == "filters" || tc.source == "sorts") && linked != 1 {
				t.Fatalf("collections=%d linked=%d", collections, linked)
			}
		})
	}
}

func TestFederatedSelectorAndRetryIsolation(t *testing.T) {
	var good, bad, failed, directoryCalls atomic.Int32
	a, err := agent.New(agent.AgentOptions{
		DirectoryHTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			if directoryCalls.Add(1) == 1 {
				return response(429, "", http.Header{"Retry-After": {"0"}}, "application/json"), nil
			}
			return response(200, directoryResults, nil, "application/json"), nil
		})},
		ServiceClient: func(_ context.Context, s directory.Service) (*agent.ServiceClient, error) {
			return agent.NewServiceClient(agent.ServiceClientOptions{ServiceURL: s.ServiceOrigin, HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/.well-known/odp" {
					caps := refinableFilters("color")
					if r.URL.Host == "bad.example" {
						caps.Filters.Inline[0].Refinable = false
					}
					return response(200, withCapabilities(documentJSON("get-offering", "list-offerings", "search-offerings"), caps), nil, service.MediaType), nil
				}
				switch r.URL.Host {
				case "bad.example":
					bad.Add(1)
				case "slow.example":
					failed.Add(1)
					return response(503, "", http.Header{"Retry-After": {"0"}}, service.ProblemMediaType), nil
				case "fast.example":
					good.Add(1)
				}
				return response(200, `{"odp_version":"1.0","items":[],"refinements":[{"filter_id":"color","values":[{"value":"red","count":9}]}]}`, nil, service.MediaType), nil
			})}})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	results, err := collect(a.SearchOfferingResultsAcrossServices(t.Context(), agent.FederatedSearchRequest{Offerings: agent.OfferingSearchOptions{Query: "plants", Refinements: []string{"color"}}}))
	var invalid *odp.ValidationError
	var failure *agent.RequestError
	if err != nil || len(results) != 3 {
		t.Fatalf("results=%v err=%v", results, err)
	}
	if !errors.As(results[0].Err, &failure) || failure.Status != 503 || !errors.As(results[2].Err, &invalid) {
		t.Fatalf("unexpected Service errors: %v", results)
	}
	groups := results[1].Refinements
	if results[1].Err != nil || len(groups) != 1 || len(groups[0].Values) != 1 || groups[0].Values[0].Count != 9 {
		t.Fatalf("unaffected Service: %v", results[1])
	}
	if directoryCalls.Load() != 2 || good.Load() != 1 || bad.Load() != 0 || failed.Load() != 3 {
		t.Fatalf("directory=%d posts=%d/%d/%d", directoryCalls.Load(), good.Load(), bad.Load(), failed.Load())
	}
}

func TestFilterValueTypes(t *testing.T) {
	for _, tc := range []struct {
		kind           odp.FilterType
		operator       odp.FilterOperator
		valid, invalid string
	}{
		{odp.FilterInteger, odp.OperatorEqual, "1.0", "1.5"},
		{odp.FilterNumber, odp.OperatorGreaterThan, "1.5", `"1.5"`},
		{odp.FilterDecimal, odp.OperatorEqual, `"-0.25"`, `"1e2"`},
		{odp.FilterDate, odp.OperatorEqual, `"2024-02-29"`, `"2025-02-29"`},
		{odp.FilterDateTime, odp.OperatorEqual, `"2026-01-01T10:20:00Z"`, `"2026-01-01T10:20:00"`},
		{odp.FilterDecimal, odp.OperatorIn, `["1.000000000000000001","1.000000000000000002"]`, `["1.0","1.00"]`},
		{odp.FilterDateTime, odp.OperatorIn, `["2026-01-01T10:20:00.1234567891Z","2026-01-01T11:20:00.1234567892+01:00"]`, `["2026-01-01T10:20:00Z","2026-01-01T11:20:00.000+01:00"]`},
		{odp.FilterString, odp.OperatorIn, `["red","blue"]`, `["red",42]`},
		{odp.FilterString, odp.OperatorIn, `["red"]`, `"red"`},
		{odp.FilterString, odp.OperatorExists, "false", `"false"`},
		{odp.FilterString, odp.OperatorEqual, `"red"`, `["red"]`},
	} {
		t.Run(string(tc.kind)+"/"+string(tc.operator), func(t *testing.T) {
			caps := refinableFilters("value")
			def := &caps.Filters.Inline[0]
			def.Type, def.Operators, def.Refinable = tc.kind, []odp.FilterOperator{tc.operator}, false
			posts := 0
			c := readClient(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/.well-known/odp" {
					return response(200, withCapabilities(documentJSON("get-offering", "list-offerings", "search-offerings"), caps), nil, service.MediaType), nil
				}
				posts++
				return response(200, `{"odp_version":"1.0","items":[]}`, nil, service.MediaType), nil
			})
			search := func(value string) error {
				_, err := collect(c.SearchOfferings(t.Context(), agent.OfferingSearchOptions{Filters: []odp.FilterExpression{{ID: "value", Operator: tc.operator, Value: json.RawMessage(value)}}}))
				return err
			}
			var invalid *odp.ValidationError
			if err := search(tc.invalid); !errors.As(err, &invalid) || posts != 0 {
				t.Fatalf("invalid: posts=%d err=%v", posts, err)
			}
			if err := search(tc.valid); err != nil || posts != 1 {
				t.Fatalf("valid: posts=%d err=%v", posts, err)
			}
		})
	}
}

func TestQuarantinedSortWithUnavailableCollection(t *testing.T) {
	caps := &odp.SearchCapabilities{
		Filters: &odp.FilterCapabilitySource{Linked: &odp.CapabilityLink{Href: "/filters"}},
		Sorts: &odp.SortCapabilitySource{Inline: []odp.SortDefinition{{
			ID: "smallest", Title: "Smallest", Description: "Smallest first",
			Keys: []odp.SortKey{{FilterID: "size", Direction: odp.SortAscending, Missing: odp.MissingLast}},
		}}},
	}
	document := withCapabilities(documentJSON("get-offering", "list-offerings", "search-offerings"), caps)
	posts := 0
	client := readClient(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/.well-known/odp":
			return response(200, document, nil, service.MediaType), nil
		case "/filters":
			return response(503, "", http.Header{"Retry-After": {"60"}}, service.ProblemMediaType), nil
		default:
			if r.Method != "POST" {
				t.Fatalf("unexpected read %v", r.URL)
			}
			posts++
			var body odp.OfferingSearchRequest
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.CollectionID != "plants" || body.Sort != "local" {
				t.Errorf("unexpected search %#v", body)
			}
			return response(200, `{"odp_version":"1.0","items":[]}`, nil, service.MediaType), nil
		}
	})
	search := func(sort string) error {
		_, err := collect(client.SearchOfferings(t.Context(), agent.OfferingSearchOptions{CollectionID: "plants", Query: "plant", Sort: sort}))
		return err
	}
	var invalid *odp.ValidationError
	if err := search("smallest"); !errors.As(err, &invalid) || posts != 0 {
		t.Fatalf("quarantined: posts=%d err=%v", posts, err)
	}
	if err := search("local"); err != nil || posts != 1 {
		t.Fatalf("unknown: posts=%d err=%v", posts, err)
	}
}
