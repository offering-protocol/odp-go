package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"strconv"
	"time"

	odp "github.com/offering-protocol/odp-go"
	"github.com/offering-protocol/odp-go/internal/jsonvalue"
	"github.com/offering-protocol/odp-go/internal/readretry"
)

const (
	maximumDocumentDepth = 8
	maximumRequestBytes  = maximumDocumentBytes
	maximumResourceDepth = 16
	// A traversal bound that stops a runaway continuation chain. The draft sets no page count for
	// catalog pagination; its only 16-page limit governs a linked capability source.
	maximumTraversalPages = 10_000
)

// refinementPolicy states whether a response may carry refinements at all, and which filters the
// request asked to refine on. Only the initial response of a search that asked for them may.
type refinementPolicy struct {
	allowed   map[string]bool
	permitted bool
}

func searchRefinementPolicy(requested []string) refinementPolicy {
	if len(requested) == 0 {
		return refinementPolicy{}
	}
	allowed := make(map[string]bool, len(requested))
	for _, id := range requested {
		allowed[id] = true
	}
	return refinementPolicy{allowed: allowed, permitted: true}
}

type ServiceClient struct {
	acceptLanguage    string
	allowLocalNetwork bool
	client            *http.Client
	fallbacks         CacheFallbacks
	initialPageSize   int
	inspectionGate    chan struct{}
	maxRedirects      int
	requestCache      cacheBackend
	requestScope      CacheScope
	serviceOrigin     string
	supportingCache   cacheBackend
	supportingClient  *http.Client
	supportingScope   CacheScope
}

func NewServiceClient(options ServiceClientOptions) (*ServiceClient, error) {
	serviceOrigin, err := odp.DeriveServiceOrigin(options.ServiceURL)
	if err != nil {
		return nil, err
	}
	if options.Cache != nil && options.ScopedCache != nil {
		return nil, errors.New("provide Cache or ScopedCache, not both")
	}
	if options.InitialPageSize == 0 {
		options.InitialPageSize = 50
	}
	if options.InitialPageSize < 1 || options.InitialPageSize > 100 {
		return nil, errors.New("initial page size must be from 1 through 100")
	}
	if options.MaxRedirects == 0 {
		options.MaxRedirects = 5
	}
	if options.MaxRedirects < 0 || options.MaxRedirects > 5 {
		return nil, errors.New("maximum redirects must be from 1 through 5")
	}
	fallbacks := options.CacheFallbacks
	if fallbacks.AttributeSchema == 0 {
		fallbacks.AttributeSchema = AttributeSchemaFallback
	}
	if fallbacks.CapabilityDefinition == 0 {
		fallbacks.CapabilityDefinition = CapabilityDefinitionFallback
	}
	if fallbacks.Collection == 0 {
		fallbacks.Collection = CollectionFallback
	}
	if fallbacks.Offering == 0 {
		fallbacks.Offering = OfferingFallback
	}
	if fallbacks.ServiceDocument == 0 {
		fallbacks.ServiceDocument = ServiceDocumentFallback
	}
	if fallbacks.AttributeSchema < 0 || fallbacks.CapabilityDefinition < 0 || fallbacks.Collection < 0 ||
		fallbacks.Offering < 0 || fallbacks.Search < 0 || fallbacks.ServiceDocument < 0 {
		return nil, errors.New("cache fallbacks cannot be negative")
	}
	base := options.HTTPClient
	if base == nil {
		base = secureHTTPClient(options.AllowLocalNetwork)
	}
	client := *base
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	supportingBase := options.SupportingHTTPClient
	if supportingBase == nil {
		supportingBase = secureHTTPClient(options.AllowLocalNetwork)
	}
	supportingClient := *supportingBase
	supportingClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	supportingClient.Jar = nil
	cache := cacheBackend{legacy: options.Cache, scoped: options.ScopedCache}
	if !cache.enabled() {
		cache.legacy = NewMemoryCache()
	}
	requestCache := cache
	var requestScope, supportingScope CacheScope
	if options.CachePartition != "" {
		requestScope = cacheScope("catalog", options.CachePartition)
	} else if options.HTTPClient != nil {
		requestCache = cacheBackend{}
	}
	if options.SupportingHTTPClient != nil {
		supportingScope = cacheScope("supporting-client", rand.Text())
	}
	return &ServiceClient{
		acceptLanguage: options.AcceptLanguage, allowLocalNetwork: options.AllowLocalNetwork, client: &client, fallbacks: fallbacks,
		initialPageSize: options.InitialPageSize, inspectionGate: make(chan struct{}, 1), maxRedirects: options.MaxRedirects,
		requestCache: requestCache, requestScope: requestScope, serviceOrigin: serviceOrigin, supportingCache: cache, supportingClient: &supportingClient, supportingScope: supportingScope,
	}, nil
}

func (client *ServiceClient) Inspect(ctx context.Context) (Inspection, error) {
	ctx = readretry.Operation(ctx)
	select {
	case client.inspectionGate <- struct{}{}:
		defer func() { <-client.inspectionGate }()
	case <-ctx.Done():
		return Inspection{}, ctx.Err()
	}
	target := client.serviceOrigin + "/.well-known/odp"
	validate := func(data []byte) error {
		if jsonvalue.Depth(data) > maximumDocumentDepth {
			return fmt.Errorf("%w: ODP Service Document exceeds its nesting-depth limit", ErrResponseLimitExceeded)
		}
		_, err := odp.ParseAgentServiceDocument(data)
		return err
	}
	result, err := client.requestCatalog(ctx, CacheServiceDocument, http.MethodGet, target, nil, maximumDocumentBytes, client.fallbacks.ServiceDocument, validate)
	if err != nil {
		return Inspection{}, err
	}
	document, err := odp.ParseAgentServiceDocument(result.body)
	if err != nil {
		return Inspection{}, err
	}
	capabilities := Capabilities{Operations: append([]odp.OperationDescriptor(nil), document.Operations...)}
	if document.Protocols != nil {
		capabilities.Enrollment = append([]odp.EnrollmentProtocol(nil), document.Protocols.Enrollment...)
		capabilities.Payments = append([]odp.PaymentProtocol(nil), document.Protocols.Payments...)
		capabilities.Trust = append([]odp.TrustProtocol(nil), document.Protocols.Trust...)
	}
	return Inspection{
		Capabilities: capabilities, Document: document, FinalURL: result.finalURL,
		Freshness: result.freshness, RequestedURL: target, ServiceOrigin: client.serviceOrigin,
	}, nil
}

func (client *ServiceClient) ListCollections(ctx context.Context, options ListOptions) iter.Seq2[odp.Collection, error] {
	return client.collectionItems(ctx, odp.OperationListCollections, "", options, nil)
}

func (client *ServiceClient) ListCollectionPages(ctx context.Context, options ListOptions) iter.Seq2[odp.Page[odp.Collection], error] {
	return client.collectionPages(ctx, odp.OperationListCollections, "", options, nil)
}

func (client *ServiceClient) SearchCollections(ctx context.Context, options CollectionSearchOptions) iter.Seq2[odp.Collection, error] {
	list := ListOptions{Limit: options.Limit, MaxItems: options.MaxItems, MaxPages: options.MaxPages, Representation: options.Representation}
	body := odp.CollectionSearchRequest{Limit: requestLimit(options.Limit, client.initialPageSize), ODPVersion: odp.Version, ParentID: options.ParentID, Query: options.Query}
	return client.collectionItems(ctx, odp.OperationSearchCollections, "", list, &body)
}

func (client *ServiceClient) SearchCollectionPages(ctx context.Context, options CollectionSearchOptions) iter.Seq2[odp.Page[odp.Collection], error] {
	list := ListOptions{Limit: options.Limit, MaxItems: options.MaxItems, MaxPages: options.MaxPages, Representation: options.Representation}
	body := odp.CollectionSearchRequest{Limit: requestLimit(options.Limit, client.initialPageSize), ODPVersion: odp.Version, ParentID: options.ParentID, Query: options.Query}
	return client.collectionPages(ctx, odp.OperationSearchCollections, "", list, &body)
}

func (client *ServiceClient) ContinueListCollections(ctx context.Context, next string, options ContinuationOptions) iter.Seq2[odp.Collection, error] {
	return client.continueCollectionItems(ctx, next, options, false)
}

func (client *ServiceClient) ContinueListCollectionPages(ctx context.Context, next string, options ContinuationOptions) iter.Seq2[odp.Page[odp.Collection], error] {
	return client.continueCollectionPages(ctx, next, options, false)
}

func (client *ServiceClient) ContinueSearchCollections(ctx context.Context, next string, options ContinuationOptions) iter.Seq2[odp.Collection, error] {
	return client.continueCollectionItems(ctx, next, options, true)
}

func (client *ServiceClient) ContinueSearchCollectionPages(ctx context.Context, next string, options ContinuationOptions) iter.Seq2[odp.Page[odp.Collection], error] {
	return client.continueCollectionPages(ctx, next, options, true)
}

func (client *ServiceClient) GetCollection(ctx context.Context, id string, representation odp.Representation) (odp.Collection, error) {
	ctx = readretry.Operation(ctx)
	data, err := client.get(ctx, odp.OperationGetCollection, id, representation, client.fallbacks.Collection)
	if err != nil {
		return odp.Collection{}, err
	}
	collection, err := parseAgentCollection(data)
	if err != nil {
		return odp.Collection{}, err
	}
	if err := requireCollectionRepresentation(collection, defaultRepresentation(representation, odp.RepresentationFull)); err != nil {
		return odp.Collection{}, err
	}
	return collection, nil
}

func (client *ServiceClient) ListOfferings(ctx context.Context, options ListOptions) iter.Seq2[odp.Offering, error] {
	return client.offeringItems(ctx, odp.OperationListOfferings, "", options, nil)
}

func (client *ServiceClient) ListOfferingPages(ctx context.Context, options ListOptions) iter.Seq2[odp.OfferingPage[odp.Offering], error] {
	return client.offeringPages(ctx, odp.OperationListOfferings, "", options, nil)
}

func (client *ServiceClient) ListCollectionOfferings(ctx context.Context, collectionID string, options ListOptions) iter.Seq2[odp.Offering, error] {
	return client.offeringItems(ctx, odp.OperationListCollectionOfferings, collectionID, options, nil)
}

func (client *ServiceClient) ListCollectionOfferingPages(ctx context.Context, collectionID string, options ListOptions) iter.Seq2[odp.OfferingPage[odp.Offering], error] {
	return client.offeringPages(ctx, odp.OperationListCollectionOfferings, collectionID, options, nil)
}

func (client *ServiceClient) SearchOfferings(ctx context.Context, options OfferingSearchOptions) iter.Seq2[odp.Offering, error] {
	list := ListOptions{Limit: options.Limit, MaxItems: options.MaxItems, MaxPages: options.MaxPages, Representation: options.Representation}
	body := odp.OfferingSearchRequest{
		CollectionID: options.CollectionID, Filters: options.Filters, IncludeDescendants: options.IncludeDescendants,
		Limit: requestLimit(options.Limit, client.initialPageSize), ODPVersion: odp.Version, Query: options.Query,
		Refinements: options.Refinements, Sort: options.Sort,
	}
	return client.offeringItems(ctx, odp.OperationSearchOfferings, "", list, &body)
}

func (client *ServiceClient) SearchOfferingPages(ctx context.Context, options OfferingSearchOptions) iter.Seq2[odp.OfferingPage[odp.Offering], error] {
	list := ListOptions{Limit: options.Limit, MaxItems: options.MaxItems, MaxPages: options.MaxPages, Representation: options.Representation}
	body := odp.OfferingSearchRequest{
		CollectionID: options.CollectionID, Filters: options.Filters, IncludeDescendants: options.IncludeDescendants,
		Limit: requestLimit(options.Limit, client.initialPageSize), ODPVersion: odp.Version, Query: options.Query,
		Refinements: options.Refinements, Sort: options.Sort,
	}
	return client.offeringPages(ctx, odp.OperationSearchOfferings, "", list, &body)
}

func (client *ServiceClient) ContinueListOfferings(ctx context.Context, next string, options ContinuationOptions) iter.Seq2[odp.Offering, error] {
	return client.continueOfferingItems(ctx, next, options, false)
}

func (client *ServiceClient) ContinueListOfferingPages(ctx context.Context, next string, options ContinuationOptions) iter.Seq2[odp.OfferingPage[odp.Offering], error] {
	return client.continueOfferingPages(ctx, next, options, false)
}

func (client *ServiceClient) ContinueSearchOfferings(ctx context.Context, next string, options ContinuationOptions) iter.Seq2[odp.Offering, error] {
	return client.continueOfferingItems(ctx, next, options, true)
}

func (client *ServiceClient) ContinueSearchOfferingPages(ctx context.Context, next string, options ContinuationOptions) iter.Seq2[odp.OfferingPage[odp.Offering], error] {
	return client.continueOfferingPages(ctx, next, options, true)
}

func (client *ServiceClient) GetOffering(ctx context.Context, id string, representation odp.Representation) (odp.Offering, error) {
	offering, _, err := client.getOffering(ctx, id, representation)
	return offering, err
}

func (client *ServiceClient) getOffering(ctx context.Context, id string, representation odp.Representation) (odp.Offering, Inspection, error) {
	ctx = readretry.Operation(ctx)
	inspection, err := client.Inspect(ctx)
	if err != nil {
		return odp.Offering{}, Inspection{}, err
	}
	data, err := client.getWithInspection(ctx, inspection, odp.OperationGetOffering, id, representation, client.fallbacks.Offering)
	if err != nil {
		return odp.Offering{}, Inspection{}, err
	}
	offering, err := parseAgentOffering(data)
	if err != nil {
		return odp.Offering{}, Inspection{}, err
	}
	if err := requireOfferingRepresentation(offering, defaultRepresentation(representation, odp.RepresentationFull)); err != nil {
		return odp.Offering{}, Inspection{}, err
	}
	return offering, inspection, nil
}

func (client *ServiceClient) get(ctx context.Context, operation odp.Operation, id string, representation odp.Representation, fallback time.Duration) ([]byte, error) {
	inspection, err := client.Inspect(ctx)
	if err != nil {
		return nil, err
	}
	return client.getWithInspection(ctx, inspection, operation, id, representation, fallback)
}

func (client *ServiceClient) getWithInspection(ctx context.Context, inspection Inspection, operation odp.Operation, id string, representation odp.Representation, fallback time.Duration) ([]byte, error) {
	if !supports(inspection.Document, operation) {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedOperation, operation)
	}
	target, err := odp.BuildOperationURL(inspection.Document.HTTP.EndpointBase, operation, client.serviceOrigin, id)
	if err != nil {
		return nil, err
	}
	query := target.Query()
	query.Set("representation", string(defaultRepresentation(representation, odp.RepresentationFull)))
	target.RawQuery = query.Encode()
	resource := CacheOffering
	if operation == odp.OperationGetCollection {
		resource = CacheCollection
	}
	validate := func(data []byte) error {
		if jsonvalue.Depth(data) > maximumResourceDepth {
			return fmt.Errorf("%w: ODP response exceeds its nesting-depth limit", ErrResponseLimitExceeded)
		}
		if operation == odp.OperationGetCollection {
			collection, err := parseAgentCollection(data)
			if err != nil {
				return err
			}
			if err := requireCollectionRepresentation(collection, defaultRepresentation(representation, odp.RepresentationFull)); err != nil {
				return err
			}
			return requireResourceID(collection.ID, id, "Collection")
		}
		offering, err := parseAgentOffering(data)
		if err != nil {
			return err
		}
		if err := requireOfferingRepresentation(offering, defaultRepresentation(representation, odp.RepresentationFull)); err != nil {
			return err
		}
		return requireResourceID(offering.ID, id, "Offering")
	}
	result, err := client.requestCatalog(ctx, resource, http.MethodGet, target.String(), nil, maximumResourceBytes, fallback, validate)
	if err != nil {
		return nil, err
	}
	return result.body, nil
}

func (client *ServiceClient) collectionItems(ctx context.Context, operation odp.Operation, id string, options ListOptions, body *odp.CollectionSearchRequest) iter.Seq2[odp.Collection, error] {
	return func(yield func(odp.Collection, error) bool) {
		count := 0
		for page, err := range client.collectionPages(ctx, operation, id, options, body) {
			if err != nil {
				yield(odp.Collection{}, err)
				return
			}
			for _, item := range page.Items {
				if options.MaxItems != 0 && count >= options.MaxItems {
					return
				}
				count++
				if !yield(item, nil) {
					return
				}
				if options.MaxItems != 0 && count >= options.MaxItems {
					return
				}
			}
		}
	}
}

func (client *ServiceClient) continueCollectionItems(ctx context.Context, next string, options ContinuationOptions, search bool) iter.Seq2[odp.Collection, error] {
	return func(yield func(odp.Collection, error) bool) {
		count := 0
		for page, err := range client.continueCollectionPages(ctx, next, options, search) {
			if err != nil {
				yield(odp.Collection{}, err)
				return
			}
			for _, item := range page.Items {
				if options.MaxItems != 0 && count >= options.MaxItems {
					return
				}
				count++
				if !yield(item, nil) {
					return
				}
				if options.MaxItems != 0 && count >= options.MaxItems {
					return
				}
			}
		}
	}
}

func (client *ServiceClient) continueCollectionPages(ctx context.Context, next string, options ContinuationOptions, search bool) iter.Seq2[odp.Page[odp.Collection], error] {
	return func(yield func(odp.Page[odp.Collection], error) bool) {
		ctx := readretry.Operation(ctx)
		list := ListOptions{MaxItems: options.MaxItems, MaxPages: options.MaxPages, Representation: options.Representation}
		if err := validateListOptions(list); err != nil {
			yield(odp.Page[odp.Collection]{}, err)
			return
		}
		representation := defaultRepresentation(options.Representation, odp.RepresentationTerse)
		validate := func(data []byte) error {
			if jsonvalue.Depth(data) > maximumResourceDepth {
				return fmt.Errorf("%w: ODP response exceeds its nesting-depth limit", ErrResponseLimitExceeded)
			}
			_, err := parseCollectionPage(data, representation)
			return err
		}
		fallback := client.fallbacks.Collection
		if search {
			fallback = client.fallbacks.Search
		}
		data, err := client.continueRequest(ctx, CacheCollectionContinuation, next, fallback, validate)
		if err != nil {
			yield(odp.Page[odp.Collection]{}, err)
			return
		}
		page, err := parseCollectionPage(data, representation)
		if err != nil {
			yield(odp.Page[odp.Collection]{}, err)
			return
		}
		client.yieldCollectionPages(ctx, page, representation, options.MaxPages, fallback, next, yield)
	}
}

func (client *ServiceClient) collectionPages(ctx context.Context, operation odp.Operation, id string, options ListOptions, search *odp.CollectionSearchRequest) iter.Seq2[odp.Page[odp.Collection], error] {
	return func(yield func(odp.Page[odp.Collection], error) bool) {
		ctx := readretry.Operation(ctx)
		if err := validateListOptions(options); err != nil {
			yield(odp.Page[odp.Collection]{}, err)
			return
		}
		initial, err := client.initialRequest(ctx, operation, id, options, searchBody(search), refinementPolicy{})
		if err != nil {
			yield(odp.Page[odp.Collection]{}, err)
			return
		}
		representation := defaultRepresentation(options.Representation, odp.RepresentationTerse)
		page, err := parseCollectionPage(initial, representation)
		if err != nil {
			yield(odp.Page[odp.Collection]{}, err)
			return
		}
		fallback := client.fallbacks.Collection
		if operation == odp.OperationSearchCollections {
			fallback = client.fallbacks.Search
		}
		client.yieldCollectionPages(ctx, page, representation, options.MaxPages, fallback, "", yield)
	}
}

func (client *ServiceClient) yieldCollectionPages(ctx context.Context, first odp.Page[odp.Collection], representation odp.Representation, maxPages int, fallback time.Duration, initialReference string, yield func(odp.Page[odp.Collection], error) bool) {
	pages := maxPages
	if pages == 0 {
		pages = maximumTraversalPages
	}
	page := first
	visited := make(map[string]struct{})
	if initialReference != "" {
		visited[initialReference] = struct{}{}
	}
	for count := 0; count < pages; count++ {
		if !yield(page, nil) || page.Next == "" {
			return
		}
		if count+1 >= pages {
			return
		}
		if _, exists := visited[page.Next]; exists {
			yield(odp.Page[odp.Collection]{}, odp.ErrPaginationLoop)
			return
		}
		visited[page.Next] = struct{}{}
		validate := func(data []byte) error {
			if jsonvalue.Depth(data) > maximumResourceDepth {
				return fmt.Errorf("%w: ODP response exceeds its nesting-depth limit", ErrResponseLimitExceeded)
			}
			_, err := parseCollectionPage(data, representation)
			return err
		}
		data, err := client.continueRequest(ctx, CacheCollectionContinuation, page.Next, fallback, validate)
		if err != nil {
			yield(odp.Page[odp.Collection]{}, err)
			return
		}
		page, err = parseCollectionPage(data, representation)
		if err != nil {
			yield(odp.Page[odp.Collection]{}, err)
			return
		}
	}
}

func (client *ServiceClient) offeringItems(ctx context.Context, operation odp.Operation, id string, options ListOptions, body *odp.OfferingSearchRequest) iter.Seq2[odp.Offering, error] {
	return func(yield func(odp.Offering, error) bool) {
		count := 0
		for page, err := range client.offeringPages(ctx, operation, id, options, body) {
			if err != nil {
				yield(odp.Offering{}, err)
				return
			}
			for _, item := range page.Items {
				if options.MaxItems != 0 && count >= options.MaxItems {
					return
				}
				count++
				if !yield(item, nil) {
					return
				}
				if options.MaxItems != 0 && count >= options.MaxItems {
					return
				}
			}
		}
	}
}

func (client *ServiceClient) continueOfferingItems(ctx context.Context, next string, options ContinuationOptions, search bool) iter.Seq2[odp.Offering, error] {
	return func(yield func(odp.Offering, error) bool) {
		count := 0
		for page, err := range client.continueOfferingPages(ctx, next, options, search) {
			if err != nil {
				yield(odp.Offering{}, err)
				return
			}
			for _, item := range page.Items {
				if options.MaxItems != 0 && count >= options.MaxItems {
					return
				}
				count++
				if !yield(item, nil) {
					return
				}
				if options.MaxItems != 0 && count >= options.MaxItems {
					return
				}
			}
		}
	}
}

func (client *ServiceClient) continueOfferingPages(ctx context.Context, next string, options ContinuationOptions, search bool) iter.Seq2[odp.OfferingPage[odp.Offering], error] {
	return func(yield func(odp.OfferingPage[odp.Offering], error) bool) {
		ctx := readretry.Operation(ctx)
		list := ListOptions{MaxItems: options.MaxItems, MaxPages: options.MaxPages, Representation: options.Representation}
		if err := validateListOptions(list); err != nil {
			yield(odp.OfferingPage[odp.Offering]{}, err)
			return
		}
		representation := defaultRepresentation(options.Representation, odp.RepresentationTerse)
		validate := func(data []byte) error {
			if jsonvalue.Depth(data) > maximumResourceDepth {
				return fmt.Errorf("%w: ODP response exceeds its nesting-depth limit", ErrResponseLimitExceeded)
			}
			_, err := parseOfferingPage(data, search, representation, refinementPolicy{})
			return err
		}
		fallback := client.fallbacks.Offering
		if search {
			fallback = client.fallbacks.Search
		}
		data, err := client.continueRequest(ctx, CacheOfferingContinuation, next, fallback, validate)
		if err != nil {
			yield(odp.OfferingPage[odp.Offering]{}, err)
			return
		}
		page, err := parseOfferingPage(data, search, representation, refinementPolicy{})
		if err != nil {
			yield(odp.OfferingPage[odp.Offering]{}, err)
			return
		}
		pages := options.MaxPages
		if pages == 0 {
			pages = maximumTraversalPages
		}
		load := func(ctx context.Context, reference string) ([]byte, error) {
			return client.continueRequest(ctx, CacheOfferingContinuation, reference, fallback, validate)
		}
		for current, err := range iterateOfferingPages(ctx, page, search, representation, pages, next, load) {
			if err != nil {
				yield(odp.OfferingPage[odp.Offering]{}, err)
				return
			}
			if !yield(current, nil) {
				return
			}
		}
	}
}

func (client *ServiceClient) offeringPages(ctx context.Context, operation odp.Operation, id string, options ListOptions, search *odp.OfferingSearchRequest) iter.Seq2[odp.OfferingPage[odp.Offering], error] {
	return func(yield func(odp.OfferingPage[odp.Offering], error) bool) {
		ctx := readretry.Operation(ctx)
		if err := validateListOptions(options); err != nil {
			yield(odp.OfferingPage[odp.Offering]{}, err)
			return
		}
		policy := refinementPolicy{}
		if search != nil {
			policy = searchRefinementPolicy(search.Refinements)
		}
		initial, err := client.initialRequest(ctx, operation, id, options, searchBody(search), policy)
		if err != nil {
			yield(odp.OfferingPage[odp.Offering]{}, err)
			return
		}
		representation := defaultRepresentation(options.Representation, odp.RepresentationTerse)
		page, err := parseOfferingPage(initial, operation == odp.OperationSearchOfferings, representation, policy)
		if err != nil {
			yield(odp.OfferingPage[odp.Offering]{}, err)
			return
		}
		pages := options.MaxPages
		if pages == 0 {
			pages = maximumTraversalPages
		}
		fallback := client.fallbacks.Offering
		if operation == odp.OperationSearchOfferings {
			fallback = client.fallbacks.Search
		}
		load := func(ctx context.Context, next string) ([]byte, error) {
			validate := func(data []byte) error {
				if jsonvalue.Depth(data) > maximumResourceDepth {
					return fmt.Errorf("%w: ODP response exceeds its nesting-depth limit", ErrResponseLimitExceeded)
				}
				_, err := parseOfferingPage(data, operation == odp.OperationSearchOfferings, representation, refinementPolicy{})
				return err
			}
			return client.continueRequest(ctx, CacheOfferingContinuation, next, fallback, validate)
		}
		for current, err := range iterateOfferingPages(ctx, page, operation == odp.OperationSearchOfferings, representation, pages, "", load) {
			if err != nil {
				yield(odp.OfferingPage[odp.Offering]{}, err)
				return
			}
			if !yield(current, nil) {
				return
			}
		}
	}
}

// searchBody makes the absence of a search document explicit. A nil *T stored in an any is not
// itself nil, so passing the pointer straight through would send an encoded "null" body on a list
// operation and skip the limit query parameter entirely.
func searchBody[Request any](request *Request) any {
	if request == nil {
		return nil
	}
	return request
}

func (client *ServiceClient) initialRequest(ctx context.Context, operation odp.Operation, id string, options ListOptions, body any, policy refinementPolicy) ([]byte, error) {
	inspection, err := client.Inspect(ctx)
	if err != nil {
		return nil, err
	}
	if !supports(inspection.Document, operation) {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedOperation, operation)
	}
	target, err := odp.BuildOperationURL(inspection.Document.HTTP.EndpointBase, operation, client.serviceOrigin, id)
	if err != nil {
		return nil, err
	}
	query := target.Query()
	query.Set("representation", string(defaultRepresentation(options.Representation, odp.RepresentationTerse)))
	method, err := odpMethod(operation)
	if err != nil {
		return nil, err
	}
	var encoded []byte
	if body != nil {
		encoded, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
		if len(encoded) > maximumRequestBytes || jsonvalue.Depth(encoded) > maximumResourceDepth {
			return nil, errors.New("ODP search request exceeds its resource limits")
		}
		switch operation {
		case odp.OperationSearchCollections:
			if _, err := odp.ParseCollectionSearchRequest(encoded); err != nil {
				return nil, err
			}
		case odp.OperationSearchOfferings:
			search, err := odp.ParseOfferingSearchRequest(encoded)
			if err != nil {
				return nil, err
			}
			if err := client.validateSelectors(ctx, inspection, search); err != nil {
				return nil, err
			}
		}
	} else {
		query.Set("limit", strconv.Itoa(requestLimit(options.Limit, client.initialPageSize)))
	}
	target.RawQuery = query.Encode()
	fallback := client.fallbacks.Offering
	if operation == odp.OperationListCollections {
		fallback = client.fallbacks.Collection
	}
	if operation == odp.OperationSearchCollections || operation == odp.OperationSearchOfferings {
		fallback = client.fallbacks.Search
	}
	resource := CacheOfferingList
	switch operation {
	case odp.OperationListCollections:
		resource = CacheCollectionList
	case odp.OperationSearchCollections:
		resource = CacheCollectionSearch
	case odp.OperationSearchOfferings:
		resource = CacheOfferingSearch
	}
	validate := func(data []byte) error {
		if jsonvalue.Depth(data) > maximumResourceDepth {
			return fmt.Errorf("%w: ODP response exceeds its nesting-depth limit", ErrResponseLimitExceeded)
		}
		if operation == odp.OperationListCollections || operation == odp.OperationSearchCollections {
			_, err := parseCollectionPage(data, defaultRepresentation(options.Representation, odp.RepresentationTerse))
			return err
		}
		_, err := parseOfferingPage(data, operation == odp.OperationSearchOfferings, defaultRepresentation(options.Representation, odp.RepresentationTerse), policy)
		return err
	}
	result, err := client.requestCatalog(ctx, resource, method, target.String(), encoded, maximumResourceBytes, fallback, validate)
	if err != nil {
		return nil, err
	}
	return result.body, nil
}

func (client *ServiceClient) requestCatalog(ctx context.Context, resource CacheResource, method, target string, body []byte, maximumBytes int64, fallback time.Duration, validate func([]byte) error) (responseData, error) {
	identity := cacheIdentity(client.requestScope, resource, client.allowLocalNetwork, method, target, client.acceptLanguage, body, fallback)
	return request(ctx, client.client, method, target, body, client.acceptLanguage, client.maxRedirects, maximumBytes, client.requestCache, identity, fallback, validate)
}

func (client *ServiceClient) continueRequest(ctx context.Context, resource CacheResource, reference string, fallback time.Duration, validate func([]byte) error) ([]byte, error) {
	target, err := odp.ResolveContinuation(reference, client.serviceOrigin)
	if err != nil {
		return nil, err
	}
	result, err := client.requestCatalog(ctx, resource, http.MethodGet, target.String(), nil, maximumResourceBytes, fallback, validate)
	if err != nil {
		return nil, err
	}
	return result.body, nil
}

func parseCollectionPage(data []byte, representation odp.Representation) (odp.Page[odp.Collection], error) {
	page, err := parseAgentCollectionPage(data)
	if err != nil {
		return odp.Page[odp.Collection]{}, err
	}
	if len(page.Items) > 100 {
		return odp.Page[odp.Collection]{}, errors.New("ODP page cannot contain more than 100 items")
	}
	for _, item := range page.Items {
		// VER-03: a nested item inherits the version of its containing document and cannot restate
		// it, so a page whose items repeat it is not a document this Agent can rely on.
		if item.ODPVersion != "" {
			return odp.Page[odp.Collection]{}, errors.New("ODP page item cannot restate odp_version")
		}
		candidate := item
		candidate.ODPVersion = page.ODPVersion
		encoded, err := json.Marshal(candidate)
		if err != nil {
			return odp.Page[odp.Collection]{}, err
		}
		validated, err := parseAgentCollection(encoded)
		if err != nil {
			return odp.Page[odp.Collection]{}, err
		}
		if err := requireCollectionRepresentation(validated, representation); err != nil {
			return odp.Page[odp.Collection]{}, err
		}
	}
	return page, nil
}

func parseOfferingPage(data []byte, search bool, representation odp.Representation, policy refinementPolicy) (odp.OfferingPage[odp.Offering], error) {
	if search {
		page, err := parseAgentOfferingSearchResponse(data)
		if err != nil {
			return odp.OfferingPage[odp.Offering]{}, err
		}
		return validateOfferingPage(page, representation, policy)
	}
	page, err := parseAgentOfferingPage(data)
	if err != nil {
		return odp.OfferingPage[odp.Offering]{}, err
	}
	return validateOfferingPage(odp.OfferingPage[odp.Offering]{Additional: page.Additional, AuthExpands: page.AuthExpands, Items: page.Items, Next: page.Next, ODPVersion: page.ODPVersion}, representation, policy)
}

func validateOfferingPage(page odp.OfferingPage[odp.Offering], representation odp.Representation, policy refinementPolicy) (odp.OfferingPage[odp.Offering], error) {
	if len(page.Items) > 100 {
		return odp.OfferingPage[odp.Offering]{}, errors.New("ODP page cannot contain more than 100 items")
	}
	if err := requireRefinements(page.Refinements, policy); err != nil {
		return odp.OfferingPage[odp.Offering]{}, err
	}
	for _, item := range page.Items {
		// VER-03: a nested item inherits the version of its containing document and cannot restate
		// it, so a page whose items repeat it is not a document this Agent can rely on.
		if item.ODPVersion != "" {
			return odp.OfferingPage[odp.Offering]{}, errors.New("ODP page item cannot restate odp_version")
		}
		candidate := item
		candidate.ODPVersion = page.ODPVersion
		encoded, err := json.Marshal(candidate)
		if err != nil {
			return odp.OfferingPage[odp.Offering]{}, err
		}
		validated, err := parseAgentOffering(encoded)
		if err != nil {
			return odp.OfferingPage[odp.Offering]{}, err
		}
		if err := requireOfferingRepresentation(validated, representation); err != nil {
			return odp.OfferingPage[odp.Offering]{}, err
		}
	}
	return page, nil
}

// OFR-14, OFR-15 and FLT-30: refinements appear only on the initial response of a search that
// asked for them, name only filters that were asked for, and name each of those at most once.
func requireRefinements(groups []odp.RefinementGroup, policy refinementPolicy) error {
	if len(groups) == 0 {
		return nil
	}
	if !policy.permitted {
		return errors.New("ODP Offering search returned refinements that were not requested")
	}
	returned := map[string]bool{}
	for _, group := range groups {
		if !policy.allowed[group.FilterID] {
			return fmt.Errorf("ODP Offering search returned refinement %s that was not requested", group.FilterID)
		}
		if returned[group.FilterID] {
			return fmt.Errorf("ODP Offering search returned refinement %s more than once", group.FilterID)
		}
		returned[group.FilterID] = true
	}
	return nil
}

func requireOfferingRepresentation(offering odp.Offering, representation odp.Representation) error {
	if representation == odp.RepresentationTerse && len(offering.Actions) != 0 {
		return errors.New("ODP Terse Offering cannot contain Actions")
	}
	if representation == odp.RepresentationFull && len(offering.DetailFields) != 0 {
		return errors.New("ODP Full Offering cannot contain detail_fields")
	}
	return nil
}

func requireResourceID(actual, expected, resourceType string) error {
	if actual != expected {
		return fmt.Errorf("ODP %s identifier does not match its request path", resourceType)
	}
	return nil
}

func requireCollectionRepresentation(collection odp.Collection, representation odp.Representation) error {
	if representation == odp.RepresentationFull && len(collection.DetailFields) != 0 {
		return errors.New("ODP Full Collection cannot contain detail_fields")
	}
	return nil
}

func iterateOfferingPages(ctx context.Context, first odp.OfferingPage[odp.Offering], search bool, representation odp.Representation, maximumPages int, initialReference string, load func(context.Context, string) ([]byte, error)) iter.Seq2[odp.OfferingPage[odp.Offering], error] {
	return func(yield func(odp.OfferingPage[odp.Offering], error) bool) {
		page := first
		visited := make(map[string]struct{})
		if initialReference != "" {
			visited[initialReference] = struct{}{}
		}
		for count := 0; count < maximumPages; count++ {
			if !yield(page, nil) || page.Next == "" {
				return
			}
			if count+1 >= maximumPages {
				return
			}
			if _, exists := visited[page.Next]; exists {
				yield(odp.OfferingPage[odp.Offering]{}, odp.ErrPaginationLoop)
				return
			}
			visited[page.Next] = struct{}{}
			data, err := load(ctx, page.Next)
			if err != nil {
				yield(odp.OfferingPage[odp.Offering]{}, err)
				return
			}
			page, err = parseOfferingPage(data, search, representation, refinementPolicy{})
			if err != nil {
				yield(odp.OfferingPage[odp.Offering]{}, err)
				return
			}
		}
	}
}

func validateListOptions(options ListOptions) error {
	if options.Limit < 0 || options.Limit > 100 {
		return errors.New("limit must be from 1 through 100")
	}
	if options.MaxItems < 0 || options.MaxItems > 10_000 {
		return errors.New("maximum items must be from 1 through 10000")
	}
	if options.MaxPages < 0 || options.MaxPages > maximumTraversalPages {
		return fmt.Errorf("maximum pages must be from 1 through %d", maximumTraversalPages)
	}
	if options.Representation != "" && options.Representation != odp.RepresentationTerse && options.Representation != odp.RepresentationFull {
		return errors.New("representation must be terse or full")
	}
	return nil
}

func parseAgentCollection(data []byte) (odp.Collection, error) {
	filtered, err := odp.NormalizeAgentResponse(data, "collection")
	if err != nil {
		return odp.Collection{}, err
	}
	return odp.ParseCollection(filtered)
}

func parseAgentOffering(data []byte) (odp.Offering, error) {
	filtered, err := odp.NormalizeAgentResponse(data, "offering")
	if err != nil {
		return odp.Offering{}, err
	}
	return odp.ParseOffering(filtered)
}

func parseAgentCollectionPage(data []byte) (odp.Page[odp.Collection], error) {
	filtered, err := odp.NormalizeAgentResponse(data, "collection-page")
	if err != nil {
		return odp.Page[odp.Collection]{}, err
	}
	return odp.ParsePage[odp.Collection](filtered)
}

func parseAgentOfferingPage(data []byte) (odp.Page[odp.Offering], error) {
	filtered, err := odp.NormalizeAgentResponse(data, "offering-page")
	if err != nil {
		return odp.Page[odp.Offering]{}, err
	}
	return odp.ParsePage[odp.Offering](filtered)
}

func parseAgentOfferingSearchResponse(data []byte) (odp.OfferingPage[odp.Offering], error) {
	filtered, err := odp.NormalizeAgentResponse(data, "offering-page")
	if err != nil {
		return odp.OfferingPage[odp.Offering]{}, err
	}
	return odp.ParseOfferingSearchResponse(filtered)
}

func supports(document odp.ServiceDocument, operation odp.Operation) bool {
	for _, candidate := range document.Operations {
		if candidate.Name == operation {
			return true
		}
	}
	return false
}

func defaultRepresentation(value, fallback odp.Representation) odp.Representation {
	if value == "" {
		return fallback
	}
	return value
}

func requestLimit(value, fallback int) int {
	if value == 0 {
		return fallback
	}
	return value
}

func odpMethod(operation odp.Operation) (string, error) {
	method, ok := odp.OperationMethod(operation)
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrUnsupportedOperation, operation)
	}
	return method, nil
}
