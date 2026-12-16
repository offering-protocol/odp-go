package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	odp "github.com/offering-protocol/odp-go"
	"github.com/offering-protocol/odp-go/internal/jsonvalue"
	"github.com/offering-protocol/odp-go/internal/readretry"
)

const (
	maximumDocumentBytes = 65_536
	maximumProblemBytes  = 16_384
	maximumResourceBytes = 524_288
	mediaTypeODP         = "application/odp+json"
	mediaTypeProblem     = "application/problem+json"
)

// ErrResponseLimitExceeded reports that a response was refused because it exceeded one of the
// protocol's byte or nesting-depth limits, which the draft asks an Agent-oriented SDK to surface
// as a local RESPONSE_LIMIT_EXCEEDED failure rather than as a Service error.
var ErrResponseLimitExceeded = errors.New("RESPONSE_LIMIT_EXCEEDED")

type responseData struct {
	body      []byte
	finalURL  string
	freshness Freshness
	header    http.Header
	status    int
}

func (record *CacheRecord) followRedirect(header http.Header, scope CacheScope) bool {
	if storageForbidden(header, scope) || !supportedVary(header.Values("Vary")) {
		return false
	}
	// Resource fallback lifetimes never extend a redirect.
	until := expiry(header, scope, 0, time.Now())
	if record.RedirectExpiresAt.IsZero() || until.Before(record.RedirectExpiresAt) {
		record.RedirectExpiresAt = until
	}
	return true
}

func (record CacheRecord) matches(method, target, original string) bool {
	if record.FinalMethod != "" && record.FinalMethod != method {
		return false
	}
	if record.FinalURL == "" {
		return target == original
	}
	return record.FinalURL == target
}

func request(ctx context.Context, client *http.Client, method, target string, body []byte, acceptLanguage string, maxRedirects int, maximumBytes int64, cache cacheBackend, identity CacheRequest, fallback time.Duration, validate func([]byte) error) (responseData, error) {
	record, cached, err := cache.get(ctx, identity)
	if err != nil {
		return responseData{}, err
	}
	currentTarget := target
	if cached && record.FinalURL != "" {
		requestedOrigin, requestedErr := odp.DeriveServiceOrigin(target)
		finalOrigin, finalErr := odp.DeriveServiceOrigin(record.FinalURL)
		if requestedErr != nil || finalErr != nil || requestedOrigin != finalOrigin ||
			(method == http.MethodPost && record.FinalURL != target && record.FinalMethod == "") {
			_ = cache.delete(ctx, identity)
			cached = false
			record = CacheRecord{}
		} else if time.Now().Before(record.RedirectExpiresAt) {
			currentTarget = record.FinalURL
			if record.FinalMethod == http.MethodGet {
				method = http.MethodGet
				body = nil
			}
		} else {
			record.RedirectExpiresAt = time.Time{}
		}
	}
	current, err := url.Parse(currentTarget)
	if err != nil {
		return responseData{}, err
	}
	origin, err := odp.DeriveServiceOrigin(target)
	if err != nil {
		return responseData{}, err
	}
	for redirects := 0; ; {
		matches := cached && record.matches(method, current.String(), target)
		if matches && time.Now().Before(record.ExpiresAt) {
			if validate != nil {
				if err := validate(record.Body); err != nil {
					_ = cache.delete(ctx, identity)
					return responseData{}, err
				}
			}
			if redirects > 0 && time.Now().Before(record.RedirectExpiresAt) {
				if err := cache.set(ctx, identity, record); err != nil {
					return responseData{}, err
				}
			}
			return responseData{body: record.Body, finalURL: current.String(), freshness: FreshnessFresh, status: record.Status}, nil
		}
		var input io.Reader
		if body != nil {
			input = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, current.String(), input)
		if err != nil {
			return responseData{}, err
		}
		req.Header.Set("Accept", mediaTypeODP)
		if acceptLanguage != "" {
			req.Header.Set("Accept-Language", acceptLanguage)
		}
		if body != nil {
			req.Header.Set("Content-Type", mediaTypeODP)
		}
		canRevalidate := matches && method == http.MethodGet
		if canRevalidate {
			if record.ETag != "" {
				req.Header.Set("If-None-Match", record.ETag)
			}
			if record.LastModified != "" {
				req.Header.Set("If-Modified-Since", record.LastModified)
			}
		}
		response, err := client.Do(req)
		if err != nil {
			return responseData{}, err
		}
		if redirectStatus(response.StatusCode) {
			_ = response.Body.Close()
			if redirects >= maxRedirects {
				return responseData{}, errors.New("ODP response exceeded its redirect limit")
			}
			location := response.Header.Get("Location")
			if location == "" {
				return responseData{}, errors.New("ODP redirect omitted Location")
			}
			next, err := current.Parse(location)
			if err != nil {
				return responseData{}, fmt.Errorf("parse ODP redirect: %w", err)
			}
			nextOrigin, err := odp.DeriveServiceOrigin(next.String())
			if err != nil || nextOrigin != origin {
				return responseData{}, errors.New("ODP redirect changed Service origin")
			}
			if response.StatusCode == http.StatusSeeOther || ((response.StatusCode == http.StatusMovedPermanently || response.StatusCode == http.StatusFound) && method == http.MethodPost) {
				method = http.MethodGet
				body = nil
			}
			if !record.followRedirect(response.Header, identity.Scope) {
				if err := cache.delete(ctx, identity); err != nil {
					return responseData{}, err
				}
				cache = cacheBackend{}
				cached = false
			}
			redirects++
			current = next
			continue
		}
		responseLimit := maximumBytes
		if response.StatusCode < 200 || response.StatusCode > 299 {
			responseLimit = min(responseLimit, maximumProblemBytes)
		}
		result, err := consumeResponse(response, responseLimit)
		if err != nil {
			if response.StatusCode >= 400 && errors.Is(err, ErrResponseLimitExceeded) {
				return responseData{}, fmt.Errorf("%w: %w", responseError(responseData{status: response.StatusCode, header: response.Header}), err)
			}
			return responseData{}, err
		}
		result.finalURL = current.String()
		if result.status == http.StatusNotModified {
			if !canRevalidate {
				return responseData{}, errors.New("ODP response returned 304 without a cached representation for GET")
			}
			// A 304 that echoes a validator names the representation it is confirming. When that is
			// not the one held, the cached body is a different representation and serving it answers
			// with content the Service did not confirm.
			if echoed := response.Header.Get("ETag"); echoed != "" && echoed != record.ETag {
				_ = cache.delete(ctx, identity)
				return responseData{}, errors.New("ODP 304 confirmed a validator the cache does not hold")
			}
			// Revalidation can introduce a Vary the cache key does not cover; refreshing the entry
			// anyway would serve one variant for every request.
			if !supportedVary(response.Header.Values("Vary")) {
				if err := cache.delete(ctx, identity); err != nil {
					return responseData{}, err
				}
				return responseData{body: record.Body, finalURL: current.String(), freshness: FreshnessRevalidated, status: record.Status}, nil
			}
			if validate != nil {
				if err := validate(record.Body); err != nil {
					_ = cache.delete(ctx, identity)
					return responseData{}, err
				}
			}
			now := time.Now()
			if hasFreshnessDirective(response.Header, identity.Scope) {
				record.ExpiresAt = expiry(response.Header, identity.Scope, fallback, now)
			} else {
				lifetime := time.Duration(0)
				if !record.StoredAt.IsZero() {
					lifetime = record.ExpiresAt.Sub(record.StoredAt)
				}
				if lifetime < 0 {
					lifetime = 0
				}
				record.ExpiresAt = now.Add(lifetime)
			}
			if value := response.Header.Get("ETag"); value != "" {
				record.ETag = value
			}
			if value := response.Header.Get("Last-Modified"); value != "" {
				record.LastModified = value
			}
			record.FinalURL = current.String()
			record.StoredAt = now
			if storageForbidden(response.Header, identity.Scope) {
				if err := cache.delete(ctx, identity); err != nil {
					return responseData{}, err
				}
				return responseData{body: record.Body, finalURL: record.FinalURL, freshness: FreshnessRevalidated, status: record.Status}, nil
			}
			if err := cache.set(ctx, identity, record); err != nil {
				return responseData{}, err
			}
			return responseData{body: record.Body, finalURL: record.FinalURL, freshness: FreshnessRevalidated, status: record.Status}, nil
		}
		if result.status < 200 || result.status > 299 {
			retry, err := readretry.Wait(ctx, result.status, result.header)
			if err != nil {
				return responseData{}, err
			}
			if retry {
				continue
			}
			return responseData{}, responseError(result)
		}
		if validate != nil {
			if err := validate(result.body); err != nil {
				return responseData{}, err
			}
		}
		if cache.enabled() && identity.Key != "" {
			if cacheable(method, response.Header, identity.Scope, fallback) {
				now := time.Now()
				record = CacheRecord{
					RedirectExpiresAt: record.RedirectExpiresAt, FinalMethod: method,
					Body: result.body, ETag: response.Header.Get("ETag"), ExpiresAt: expiry(response.Header, identity.Scope, fallback, now),
					FinalURL: current.String(), LastModified: response.Header.Get("Last-Modified"), Status: result.status, StoredAt: now,
				}
				if err := cache.set(ctx, identity, record); err != nil {
					return responseData{}, err
				}
			} else if err := cache.delete(ctx, identity); err != nil {
				return responseData{}, err
			}
		}
		result.freshness = FreshnessFetched
		return result, nil
	}
}

func consumeResponse(response *http.Response, limit int64) (responseData, error) {
	defer response.Body.Close()
	if response.ContentLength > limit {
		return responseData{}, fmt.Errorf("%w: ODP response exceeds its byte limit", ErrResponseLimitExceeded)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return responseData{}, err
	}
	if int64(len(body)) > limit {
		return responseData{}, fmt.Errorf("%w: ODP response exceeds its byte limit", ErrResponseLimitExceeded)
	}
	if !utf8.Valid(body) {
		return responseData{}, errors.New("ODP response must use UTF-8")
	}
	if response.StatusCode >= 200 && response.StatusCode <= 299 {
		mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
		if err != nil || mediaType != mediaTypeODP {
			return responseData{}, errors.New("ODP response has an unsupported media type")
		}
	}
	return responseData{body: body, header: response.Header.Clone(), status: response.StatusCode}, nil
}

func responseError(response responseData) error {
	var problem *odp.ProblemDetails
	if mediaType, _, _ := mime.ParseMediaType(response.header.Get("Content-Type")); mediaType == mediaTypeProblem && jsonvalue.Depth(response.body) <= maximumResourceDepth {
		filtered, err := odp.NormalizeAgentResponse(response.body, "problem")
		if err != nil {
			filtered = response.body
		}
		parsed, err := odp.ParseProblemResponse(filtered, response.status)
		if err == nil {
			problem = &parsed
		}
	}
	code := "HTTP_ERROR"
	if problem != nil {
		code = problem.Code
	}
	return &RequestError{
		Code: code, Header: response.header.Clone(), Problem: problem,
		Retryable: response.status == http.StatusTooManyRequests || response.status >= 500, Status: response.status,
	}
}

func expiry(header http.Header, scope CacheScope, fallback time.Duration, now time.Time) time.Time {
	control := responseCacheDirectives(header)
	if _, found := control["no-store"]; found {
		return now
	}
	if _, found := control["no-cache"]; found {
		return now
	}
	if value, found := freshnessMaxAge(control, scope); found {
		seconds, err := strconv.ParseInt(value, 10, 64)
		if err == nil && seconds >= 0 {
			age, ageErr := strconv.ParseInt(strings.TrimSpace(header.Get("Age")), 10, 64)
			if ageErr == nil && age > 0 {
				seconds = max(0, seconds-age)
			}
			return now.Add(time.Duration(min(seconds, int64((1<<63-1)/time.Second))) * time.Second)
		}
		if scope.Partition == "" {
			if _, sharedAge := control["s-maxage"]; sharedAge {
				return now
			}
		}
	}
	if value, err := http.ParseTime(header.Get("Expires")); err == nil {
		return value
	}
	return now.Add(fallback)
}

func cacheDirectives(value string) map[string]string {
	result := make(map[string]string)
	for _, directive := range strings.Split(value, ",") {
		name, raw, found := strings.Cut(strings.TrimSpace(directive), "=")
		name = strings.ToLower(name)
		if name == "" {
			continue
		}
		if !found {
			result[name] = ""
			continue
		}
		result[name] = strings.Trim(strings.TrimSpace(raw), `"`)
	}
	return result
}

func responseCacheDirectives(header http.Header) map[string]string {
	return cacheDirectives(strings.Join(header.Values("Cache-Control"), ","))
}

func freshnessMaxAge(control map[string]string, scope CacheScope) (string, bool) {
	if scope.Partition == "" {
		if value, found := control["s-maxage"]; found {
			return value, true
		}
	}
	value, found := control["max-age"]
	return value, found
}

func hasFreshnessDirective(header http.Header, scope CacheScope) bool {
	control := responseCacheDirectives(header)
	_, noCache := control["no-cache"]
	_, noStore := control["no-store"]
	return noCache || noStore || explicitFreshness(header, control, scope)
}

func cacheable(method string, header http.Header, scope CacheScope, fallback time.Duration) bool {
	if fallback < 0 || (method != http.MethodGet && method != http.MethodPost) {
		return false
	}
	if !supportedVary(header.Values("Vary")) {
		return false
	}
	control := responseCacheDirectives(header)
	if storageForbiddenBy(control, scope) {
		return false
	}
	_, noCache := control["no-cache"]
	return (method == http.MethodGet && (fallback > 0 || noCache)) || explicitFreshness(header, control, scope)
}

func supportedVary(headers []string) bool {
	for _, header := range headers {
		for _, name := range strings.Split(header, ",") {
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "", "accept", "accept-language", "content-type":
			default:
				return false
			}
		}
	}
	return true
}

func explicitFreshness(header http.Header, control map[string]string, scope CacheScope) bool {
	_, maximumAge := freshnessMaxAge(control, scope)
	return maximumAge || header.Get("Expires") != ""
}

func storageForbidden(header http.Header, scope CacheScope) bool {
	return storageForbiddenBy(responseCacheDirectives(header), scope)
}

func storageForbiddenBy(directives map[string]string, scope CacheScope) bool {
	_, private := directives["private"]
	_, noStore := directives["no-store"]
	return noStore || (private && scope.Partition == "")
}

func redirectStatus(status int) bool {
	return status == http.StatusMovedPermanently || status == http.StatusFound || status == http.StatusSeeOther || status == http.StatusTemporaryRedirect || status == http.StatusPermanentRedirect
}
