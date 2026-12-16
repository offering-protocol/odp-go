# ODP Agent package

Package `agent` composes the Agent side of ODP. It inspects live Service Documents, navigates one
Service's catalog, and performs bounded discovery across Services returned by the canonical
directory.

## Inspect a Service

```go
client, err := agent.NewServiceClient(agent.ServiceClientOptions{
	ServiceURL: "https://compute.example",
})
if err != nil {
	return err
}

inspection, err := client.Inspect(ctx)
if err != nil {
	return err
}

inspection.Capabilities.Operations
inspection.Capabilities.Enrollment
inspection.Capabilities.Payments
```

The client validates `/.well-known/odp`, accepts at most five same-origin redirects, and applies a
four-hour fallback freshness when the Service does not publish HTTP cache metadata. Supply a
`Cache` for persistent storage; otherwise each client owns an in-memory cache.

The default HTTP clients resolve every destination, reject non-public addresses, pin connections to
the validated address, and ignore environment proxy settings. Local HTTP development is disabled
by default. Set `AllowLocalNetwork: true` only for an explicit `localhost`, `127.0.0.1`, or `::1`
Service. A caller-supplied `HTTPClient` or `SupportingHTTPClient` owns equivalent network policy.

## Navigate a catalog

List and search methods return lazy Go iterators. Iteration stops network activity when the caller
stops consuming results.

```go
for offering, err := range client.ListOfferings(ctx, agent.ListOptions{MaxItems: 20}) {
	if err != nil {
		return err
	}
	consume(offering)
}

for offering, err := range client.SearchOfferings(ctx, agent.OfferingSearchOptions{
	Query:    "gpu",
	MaxItems: 10,
}) {
	if err != nil {
		return err
	}
	consume(offering)
}

offering, err := client.GetOffering(ctx, "gpu-h100", odp.RepresentationFull)

details, err := client.GetOfferingDetails(ctx, "gpu-h100")
```

The same client lists, retrieves, and searches Collections and lists the direct Offerings in a
Collection. Page methods expose continuations and search refinements when page-level metadata is
needed.

Short-lived clients can resume a Service-provided continuation with the corresponding
`ContinueList...` or `ContinueSearch...` item or page method. The client retrieves the opaque
reference with GET and applies the same-origin, response, redirect, and traversal limits.

Service Documents use a four-hour fallback freshness, Collections use one hour, and Offerings use
five minutes. Service-provided `Cache-Control` or `Expires` metadata takes precedence. Search
responses are cached only when the Service supplies explicit freshness metadata. Stale searches use an
unconditional POST. A redirect that changes the method to GET allows conditional validation of
the GET target. Supplying a custom HTTP client disables catalog caching unless `CachePartition`
identifies its stable access context. This prevents authenticated or payment-dependent
representations from sharing a public cache key.

`RequestError` preserves ODP Problem Details and response headers, exposes a stable error code, and
marks rate-limit and server failures as retryable so application transports can compose AEP, MPP,
and x402 challenges.

### Compose authentication and payment transport

`ServiceClientOptions.HTTPClient` is the boundary for AEP credentials, MPP payments, x402 payments,
and application-specific HTTP policy. For example, an application can add an existing
credential through a standard `http.RoundTripper`:

```go
type credentialTransport struct {
	credential string
	next       http.RoundTripper
}

func (transport credentialTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	prepared := request.Clone(request.Context())
	prepared.Header.Set("Authorization", "Bearer "+transport.credential)
	return transport.next.RoundTrip(prepared)
}

httpClient := &http.Client{Transport: credentialTransport{
	credential: credential,
	next:       http.DefaultTransport,
}}

client, err := agent.NewServiceClient(agent.ServiceClientOptions{
	CachePartition: principalID,
	HTTPClient:     httpClient,
	ServiceURL:     "https://compute.example",
})
```

A live AEP, MPP, or x402 implementation can perform its challenge flow at the same transport
boundary. Set `CachePartition` to a stable identifier for the authenticated principal and access
context. Do not reuse one partition across anonymous users or different credentials.

## Use search capabilities and Offering details

Capability methods combine Service-wide definitions with the selected Collection and resolve linked
definition pages. Duplicate definitions and Sorts that reference unavailable Filters are omitted and
reported through `SearchCapabilityCatalog.Issues`.

Offering searches validate filters, sorts and refinements against each Service’s effective catalog
before sending the search. A known contradiction returns an `*odp.ValidationError` for that Service.
When a linked source cannot be read, unknown identifiers of that kind are left for the Service to
validate. A scoped search without an advertised `get-collection` operation checks Service-wide
definitions and preserves the requested Collection scope.

```go
capabilities, err := client.GetOfferingSearchCapabilities(ctx, "accelerators")
if err != nil {
	return err
}

memory := capabilities.Filters["accelerator-memory"]
```

`GetOfferingDetails` validates Attributes against the Offering's JSON Schema, bundles external
schema references, and converts Action targets to absolute URLs. Unavailable schemas, invalid
Attributes, and unusable Actions are omitted from the corresponding enriched fields and reported in
`OfferingDetails.Issues`; the protocol Offering remains available in `OfferingDetails.Offering`.

```go
details, err := client.GetOfferingDetails(ctx, "gpu-h100")
if err != nil {
	return err
}

resolved, err := client.ResolveAction(ctx, "gpu-h100", "purchase")
if err != nil {
	return err
}
```

`ResolveAction` returns an HTTP Action's request schema or an OpenAPI 3.1 document and its uniquely
selected operation. It does not invoke the Action. An OpenAPI Action may omit its URL when the
Service Document declares `http.openapi.url`; an Action URL overrides that Service-wide default.
Supporting schemas and OpenAPI documents use a separate anonymous HTTP client and must use HTTPS.
Supply `SupportingHTTPClient` only when those requests need custom network transport; keep it free
of Service credentials. Attribute Schemas use a 24-hour fallback freshness, while OpenAPI documents
require explicit HTTP freshness metadata. Cross-document schema composition uses `$ref`;
`$dynamicRef` accepts only a fragment reference such as `#node`.

Attribute Schema processing is limited to 256 KiB per document, 16 documents, eight reference
levels, and one MiB for the complete graph. OpenAPI documents are limited to one MiB and 32 JSON
nesting levels. These are SDK safety ceilings. Callers can impose a shorter processing deadline
through the operation's `context.Context` but cannot raise the ceilings.

## Discover Offerings across Services

`Agent` searches Services through the canonical directory, then queries each selected Service with
bounded concurrency. Events remain in directory order. A failed Service produces an issue event
without discarding successful results from other Services.

```go
odpAgent, err := agent.New(agent.AgentOptions{Environment: directory.Sandbox})
if err != nil {
	return err
}

request := agent.FederatedSearchRequest{
	Services: directory.SearchRequest{
		Filters: &directory.ServiceFilters{Keywords: []string{"gpu"}},
	},
	Offerings: agent.OfferingSearchOptions{Query: "accelerator"},
}

for event, err := range odpAgent.SearchOfferingsAcrossServices(ctx, request) {
	if err != nil {
		return err
	}
	switch event.Type {
	case agent.DiscoveryOffering:
		consume(event.Service, *event.Offering)
	case agent.DiscoveryIssue:
		report(event.Service, event.Err)
	}
}
```

Use `SearchOfferingResultsAcrossServices(ctx, request)` to retain refinement counts.
Each `ServiceOfferingResult` identifies one Service, including Services with no matching Offerings.
Check `result.Err` for a Service failure and the iterator error for a Directory or request failure.
`result.Offerings` respects `MaxOfferingsPerService`. `result.Refinements` carries the initial page's
typed buckets, counts and count relations for the full search. Keep groups separate by Service
even when filter identifiers match. If a continuation fails, process the retained Offerings and
initial groups alongside `result.Err`. Flattened discovery emits these Offerings before the issue.

Use `SearchOfferingPageDetails` for one Service or `SearchOfferingDetailsAcrossServices`
for grouped discovery. The initial page's `Refinements` and the grouped result's `Details`
pair each accepted group with its Filter Definition in `Resolved`. Check `Issues` for
filter-specific rejections, including unresolved definitions. Missing requested groups
are allowed. Page and grouped searches retain Offerings and omit rejected groups.
Continuation pages carry no refinement details.

The defaults search at most 10 Services, retain at most 10 terse Offerings from each, and run four
Service requests concurrently. The directory origin is fixed by the selected production or sandbox
environment.

Use `errors.Is(err, agent.ErrResponseLimitExceeded)` for oversized successful reads.
For Service-specific failures, inspect `ServiceOfferingResult.Err` or `DiscoveryEvent.Err`.
Linked capability and Attribute Schema failures retain the underlying error in
`CapabilityIssue.Err` and `OfferingIssue.Err` so valid results remain usable.

Cache adapters must preserve `CacheRecord.FinalMethod`, `FinalURL`, `RedirectExpiresAt` and
`ExpiresAt`. Only an explicitly fresh redirect chain allows a lookup to skip the source.
Otherwise the client checks the source before reusing a matching target or its validators.
For oversized HTTP errors, check for `*agent.RequestError` with `errors.As` before testing
`errors.Is(err, agent.ErrResponseLimitExceeded)`. A known status and a truncated error body
can coexist. OpenAPI resolution preserves relative server declarations. The advertised source
URL is not a verified base for a relative server after a redirect.

Inspection filters unrecognized enrollment, payment, and trust protocol descriptors for compatible
Agent processing. Recognized descriptors remain subject to current-version validation.

See the [runnable Agent example](../examples/odp-agent-discovery/README.md), which clearly labels and
isolates its mock directory while querying live ODP Services.

For discovery that includes submitted Collections, call the Directory client's `Search` and
iterate its `Items`. A Collection result identifies its owning Service and remote Collection ID.
Inspect that Service, then call `GetCollection` with the ID. `SearchOfferingsAcrossServices`
continues to select Services only; it does not treat Collections as separate Services.

## Related documentation

- [Directory integration](../directory/README.md)
- [Service integration](../service/README.md)
- [Protocol models and validation](../README.md#protocol-core)
- [Normative specification and schemas](https://www.offeringprotocol.org/)

## Read retries

Agent and Directory reads share a limit of three retries and 30 seconds of total waiting per
operation, including capability reads, pages and concurrent Services. Only the failed request is
repeated. HTTP 429 and 503 honor a valid `Retry-After` delay or HTTP date within the remaining
budget and caller deadline. A missing header on 503 uses exponential backoff with jitter.
A missing header on 429, a malformed delay or a delay beyond either limit returns the typed
request error immediately. Expired continuations are never restarted. The Agent does not execute
Actions.

Pass `odp.WithoutReadRetries(ctx)` to disable automatic retries or use `context.WithTimeout` for a
shorter deadline. Canceling the context interrupts a wait.
