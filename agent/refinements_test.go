package agent_test

import (
	"context"
	"errors"
	odp "github.com/offering-protocol/odp-go"
	"github.com/offering-protocol/odp-go/agent"
	"github.com/offering-protocol/odp-go/directory"
	"github.com/offering-protocol/odp-go/service"
	"net/http"
	"slices"
	"testing"
)

func TestMixedRefinementDetails(t *testing.T) {
	for _, mode := range []string{"direct", "pages", "grouped", "results"} {
		t.Run(mode, func(t *testing.T) {
			var paths []string
			c, err := agent.NewServiceClient(agent.ServiceClientOptions{ServiceURL: "https://catalog.example", HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				paths = append(paths, r.URL.Path)
				switch r.URL.Path {
				case "/.well-known/odp":
					caps := refinableFilters("flag", "text", "price", "missing")
					caps.Filters.Inline[0].Type = odp.FilterBoolean
					caps.Filters.Inline[2].Type = odp.FilterDecimal
					return response(200, withCapabilities(documentJSON("get-offering", "list-offerings", "search-offerings"), caps), nil, service.MediaType), nil
				case "/next":
					if mode == "grouped" || mode == "results" {
						return response(410, "", nil, service.ProblemMediaType), nil
					}
					return response(200, `{"odp_version":"1.0","items":[]}`, nil, service.MediaType), nil
				default:
					return response(200, `{"odp_version":"1.0","items":[{"id":"one","name":"One"}],"next":"/next","refinements":[
 {"filter_id":"flag","values":[{"value":"true","count":1}]},
 {"filter_id":"text","values":[{"value":"true","count":0,"count_relation":"lower_bound"}]},
 {"filter_id":"price","values":[{"value":"1.0","count":1},{"value":"1.00","count":2}]},
 {"filter_id":"unknown","values":[{"value":true,"count":1}]}]}`, nil, service.MediaType), nil
				}
			})}})
			if err != nil {
				t.Fatal(err)
			}
			options := agent.OfferingSearchOptions{Query: "plant", CollectionID: "plants", Refinements: []string{"text", "flag", "price", "missing", "unknown"}}
			var details agent.RefinementDetails
			var groups []odp.RefinementGroup
			switch mode {
			case "direct":
				pages, err := collect(c.SearchOfferingPageDetails(t.Context(), options))
				if err != nil || len(pages) != 2 || len(pages[0].Page.Items) != 1 || len(pages[1].Refinements.Issues)+len(pages[1].Refinements.Resolved) != 0 {
					t.Fatalf("%+v %v", pages, err)
				}
				groups = pages[0].Page.Refinements
				details = pages[0].Refinements
			case "pages":
				pages, err := collect(c.SearchOfferingPages(t.Context(), options))
				if err != nil || len(pages) != 2 || len(pages[0].Items) != 1 {
					t.Fatalf("%+v %v", pages, err)
				}
				groups = pages[0].Refinements
			default:
				a, err := agent.New(agent.AgentOptions{DirectoryHTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return response(200, oneService, nil, "application/json"), nil
				})}, ServiceClient: func(context.Context, directory.Service) (*agent.ServiceClient, error) { return c, nil }})
				if err != nil {
					t.Fatal(err)
				}
				req := agent.FederatedSearchRequest{Offerings: options}
				var result agent.ServiceOfferingResult
				if mode == "grouped" {
					v, err := first(a.SearchOfferingDetailsAcrossServices(t.Context(), req))
					if err != nil {
						t.Fatal(err)
					}
					details = v.Details
					result = v.ServiceOfferingResult
				} else {
					result, err = first(a.SearchOfferingResultsAcrossServices(t.Context(), req))
					if err != nil {
						t.Fatal(err)
					}
				}
				var failure *agent.RequestError
				if !errors.As(result.Err, &failure) || failure.Status != 410 || len(result.Offerings) != 1 {
					t.Fatalf("%+v", result)
				}
				groups = result.Refinements
			}
			if len(groups) != 1 || groups[0].FilterID != "text" || groups[0].Values[0].Value != "true" || groups[0].Values[0].Count != 0 || groups[0].Values[0].CountRelation != "lower_bound" {
				t.Fatalf("%+v", groups)
			}
			if mode == "grouped" || mode == "direct" {
				if len(details.Resolved) != 1 || details.Resolved[0].Definition.Type != odp.FilterString || !slices.Equal(details.Issues, []agent.RefinementIssue{{FilterID: "flag", Kind: agent.RefinementIssueInvalidValue}, {FilterID: "price", Kind: agent.RefinementIssueDuplicateValue}, {FilterID: "unknown", Kind: agent.RefinementIssueUnresolvedFilter}}) {
					t.Fatalf("%+v", details)
				}
			}
			if len(paths) != 3 || paths[0] != "/.well-known/odp" || paths[2] != "/next" {
				t.Fatal(paths)
			}
		})
	}
}
