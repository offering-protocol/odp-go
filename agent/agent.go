package agent

import (
	"context"
	"errors"
	odp "github.com/offering-protocol/odp-go"
	"iter"

	"github.com/offering-protocol/odp-go/directory"
	"github.com/offering-protocol/odp-go/internal/readretry"
)

func New(options AgentOptions) (*Agent, error) {
	directoryClient := options.Directory
	if directoryClient == nil {
		var err error
		directoryClient, err = directory.New(directory.Options{Environment: options.Environment, HTTPClient: options.DirectoryHTTPClient})
		if err != nil {
			return nil, err
		}
	}
	factory := options.ServiceClient
	if factory == nil {
		factory = func(_ context.Context, service directory.Service) (*ServiceClient, error) {
			return NewServiceClient(ServiceClientOptions{ServiceURL: service.ServiceOrigin})
		}
	}
	return &Agent{directory: directoryClient, environment: directoryClient.Environment(), serviceClient: factory}, nil
}

func (agent *Agent) searchOfferingsAcrossServices(ctx context.Context, request FederatedSearchRequest) iter.Seq2[DiscoveryEvent, error] {
	return func(yield func(DiscoveryEvent, error) bool) {
		for result, err := range agent.SearchOfferingResultsAcrossServices(ctx, request) {
			if err != nil {
				yield(DiscoveryEvent{}, err)
				return
			}
			for _, offering := range result.Offerings {
				if !yield(DiscoveryEvent{Type: DiscoveryOffering, Service: result.Service, Offering: &offering}, nil) {
					return
				}
			}
			if result.Err != nil {
				if !yield(DiscoveryEvent{Type: DiscoveryIssue, Service: result.Service, Err: result.Err}, nil) {
					return
				}
			}
		}
	}
}

// SearchOfferingResultsAcrossServices yields one result per Service in directory order.
// A continuation failure leaves validated Offerings and initial refinements alongside Err.
// Directory and traversal errors end iteration.
func (agent *Agent) SearchOfferingResultsAcrossServices(ctx context.Context, request FederatedSearchRequest) iter.Seq2[ServiceOfferingResult, error] {
	return func(yield func(ServiceOfferingResult, error) bool) {
		for result, err := range agent.SearchOfferingDetailsAcrossServices(ctx, request) {
			if !yield(result.ServiceOfferingResult, err) {
				return
			}
		}
	}
}

// SearchOfferingDetailsAcrossServices retains initial refinement details alongside per-Service errors.
func (agent *Agent) SearchOfferingDetailsAcrossServices(ctx context.Context, request FederatedSearchRequest) iter.Seq2[ServiceOfferingDetails, error] {
	return func(yield func(ServiceOfferingDetails, error) bool) {
		ctx := readretry.Operation(ctx)
		maxServices, err := bounded(request.MaxServices, 10, 1, 100, "maximum Services")
		if err != nil {
			yield(ServiceOfferingDetails{}, err)
			return
		}
		maxOfferings, err := bounded(request.MaxOfferingsPerService, 10, 1, 100, "maximum Offerings per Service")
		if err != nil {
			yield(ServiceOfferingDetails{}, err)
			return
		}
		concurrency, err := bounded(request.Concurrency, 4, 1, 16, "concurrency")
		if err != nil {
			yield(ServiceOfferingDetails{}, err)
			return
		}
		services := make([]directory.Service, 0, maxServices)
		for service, err := range agent.directory.SearchServices(ctx, request.Services, directory.IterationOptions{MaxItems: maxServices}).Items {
			if err != nil {
				yield(ServiceOfferingDetails{}, err)
				return
			}
			services = append(services, service)
		}
		workContext, cancel := context.WithCancel(ctx)
		defer cancel()
		results := make([]chan ServiceOfferingDetails, len(services))
		semaphore := make(chan struct{}, concurrency)
		for index, service := range services {
			results[index] = make(chan ServiceOfferingDetails, 1)
			go func() {
				var result ServiceOfferingDetails
				select {
				case semaphore <- struct{}{}:
					defer func() { <-semaphore }()
					result = agent.searchService(workContext, service, request.Offerings, maxOfferings)
				case <-workContext.Done():
					result = ServiceOfferingDetails{ServiceOfferingResult: ServiceOfferingResult{Err: workContext.Err(), Service: service}}
				}
				select {
				case results[index] <- result:
				case <-workContext.Done():
				}
			}()
		}
		for _, result := range results {
			select {
			case value := <-result:
				if err := ctx.Err(); err != nil {
					yield(ServiceOfferingDetails{}, err)
					return
				}
				if !yield(value, nil) {
					return
				}
			case <-ctx.Done():
				yield(ServiceOfferingDetails{}, ctx.Err())
				return
			}
		}
	}
}

func (agent *Agent) searchService(ctx context.Context, service directory.Service, options OfferingSearchOptions, maximum int) ServiceOfferingDetails {
	client, err := agent.serviceClient(ctx, service)
	if err != nil {
		return ServiceOfferingDetails{ServiceOfferingResult: ServiceOfferingResult{Service: service, Err: err}}
	}
	options.MaxItems = maximum
	options.Representation = "terse"
	pages := client.SearchOfferingPageDetails(ctx, options)
	if !hasOfferingSearch(options) {
		list := ListOptions{MaxItems: maximum, Representation: "terse"}
		if options.CollectionID != "" {
			pages = client.offeringDetails(ctx, odp.OperationListCollectionOfferings, options.CollectionID, list, nil)
		} else {
			pages = client.offeringDetails(ctx, odp.OperationListOfferings, "", list, nil)
		}
	}
	result := ServiceOfferingDetails{ServiceOfferingResult: ServiceOfferingResult{Service: service}}
	first := true
	for details, err := range pages {
		page := details.Page
		if err != nil {
			result.Err = err
			return result
		}
		if first {
			first = false
			result.Refinements = page.Refinements
			result.Details = details.Refinements
		}
		remaining := maximum - len(result.Offerings)
		result.Offerings = append(result.Offerings, page.Items[:min(remaining, len(page.Items))]...)
		if len(result.Offerings) == maximum {
			break
		}
	}
	return result
}

func hasOfferingSearch(options OfferingSearchOptions) bool {
	return options.Query != "" || options.Filters != nil || options.IncludeDescendants || options.Sort != "" || options.Refinements != nil
}

func bounded(value, fallback, minimum, maximum int, name string) (int, error) {
	if value == 0 {
		value = fallback
	}
	if value < minimum || value > maximum {
		return 0, errors.New(name + " is outside its supported bounds")
	}
	return value, nil
}
