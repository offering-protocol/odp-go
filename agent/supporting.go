package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	odp "github.com/offering-protocol/odp-go"
	"github.com/offering-protocol/odp-go/internal/jsonvalue"
	"github.com/offering-protocol/odp-go/internal/readretry"
)

func (client *ServiceClient) supportingIdentity(target string, resource CacheResource, accept string, fallback time.Duration) CacheRequest {
	return cacheIdentity(client.supportingScope, resource, client.allowLocalNetwork, http.MethodGet, target, accept, nil, fallback)
}

func (client *ServiceClient) supportingJSON(ctx context.Context, target string, resource CacheResource, accept string, mediaTypes []string, maximumBytes int64, maximumDepth int, fallback time.Duration) (map[string]any, error) {
	current, err := url.Parse(target)
	if err != nil || current.Scheme != "https" || current.Host == "" {
		return nil, errors.New("ODP supporting document URL must use HTTPS")
	}
	origin, err := odp.DeriveServiceOrigin(current.String())
	if err != nil {
		return nil, err
	}
	identity := client.supportingIdentity(target, resource, accept, fallback)
	record, cached, err := client.supportingCache.get(ctx, identity)
	if err != nil {
		return nil, err
	}
	// An entry whose stored representation came from another origin is not this document.
	if cached && record.FinalURL != "" {
		storedOrigin, storedErr := odp.DeriveServiceOrigin(record.FinalURL)
		if storedErr != nil || storedOrigin != origin {
			_ = client.supportingCache.delete(ctx, identity)
			cached = false
			record = CacheRecord{}
		} else if time.Now().Before(record.RedirectExpiresAt) {
			current, err = url.Parse(record.FinalURL)
			if err != nil {
				return nil, err
			}
		} else {
			record.RedirectExpiresAt = time.Time{}
		}
	}
	allowStorage := true
	for redirects := 0; ; {
		matches := cached && record.matches(http.MethodGet, current.String(), target)
		if matches && time.Now().Before(record.ExpiresAt) {
			document, decodeErr := decodeSupportingJSON(record.Body)
			if decodeErr != nil {
				_ = client.supportingCache.delete(ctx, identity)
				return nil, decodeErr
			}
			if redirects > 0 && time.Now().Before(record.RedirectExpiresAt) {
				if err := client.supportingCache.set(ctx, identity, record); err != nil {
					return nil, err
				}
			}
			return document, nil
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, current.String(), nil)
		if err != nil {
			return nil, err
		}
		request.Header.Set("Accept", accept)
		if matches {
			if record.ETag != "" {
				request.Header.Set("If-None-Match", record.ETag)
			}
			if record.LastModified != "" {
				request.Header.Set("If-Modified-Since", record.LastModified)
			}
		}
		response, err := client.supportingClient.Do(request)
		if err != nil {
			return nil, err
		}
		if redirectStatus(response.StatusCode) {
			_ = response.Body.Close()
			if redirects >= client.maxRedirects {
				return nil, errors.New("ODP supporting document exceeded its redirect limit")
			}
			next, parseErr := current.Parse(response.Header.Get("Location"))
			if parseErr != nil || next.Scheme != "https" || next.Host == "" {
				return nil, errors.New("ODP supporting document redirect must use HTTPS")
			}
			// A redirect for a supporting document keeps the scheme, host and port it started on,
			// so a schema or OpenAPI URL cannot be pointed at another origin after the fact.
			nextOrigin, originErr := odp.DeriveServiceOrigin(next.String())
			if originErr != nil || nextOrigin != origin {
				return nil, errors.New("ODP supporting document redirect changed origin")
			}
			if !record.followRedirect(response.Header, identity.Scope) {
				if err := client.supportingCache.delete(ctx, identity); err != nil {
					return nil, err
				}
				allowStorage = false
				cached = false
			}
			redirects++
			current = next
			continue
		}
		if response.StatusCode == http.StatusNotModified && matches {
			_ = response.Body.Close()
			if echoed := response.Header.Get("ETag"); echoed != "" && echoed != record.ETag {
				_ = client.supportingCache.delete(ctx, identity)
				return nil, errors.New("ODP supporting document 304 confirmed a validator the cache does not hold")
			}
			if !supportedVary(response.Header.Values("Vary")) {
				if err := client.supportingCache.delete(ctx, identity); err != nil {
					return nil, err
				}
				return decodeSupportingJSON(record.Body)
			}
			if storageForbidden(response.Header, identity.Scope) {
				if err := client.supportingCache.delete(ctx, identity); err != nil {
					return nil, err
				}
				return decodeSupportingJSON(record.Body)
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
			if err := client.supportingCache.set(ctx, identity, record); err != nil {
				return nil, err
			}
			return decodeSupportingJSON(record.Body)
		}
		if response.StatusCode < 200 || response.StatusCode > 299 {
			_ = response.Body.Close()
			retry, err := readretry.Wait(ctx, response.StatusCode, response.Header)
			if err != nil {
				return nil, err
			}
			if retry {
				continue
			}
			return nil, responseError(responseData{status: response.StatusCode, header: response.Header})
		}
		mediaType, _, mediaErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
		if mediaErr != nil || !slices.Contains(mediaTypes, strings.ToLower(mediaType)) {
			_ = response.Body.Close()
			return nil, errors.New("ODP supporting document has an unsupported media type")
		}
		if response.ContentLength > maximumBytes {
			_ = response.Body.Close()
			return nil, fmt.Errorf("%w: ODP supporting document exceeds its byte limit", ErrResponseLimitExceeded)
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, maximumBytes+1))
		_ = response.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if int64(len(body)) > maximumBytes {
			return nil, fmt.Errorf("%w: ODP supporting document exceeds its byte limit", ErrResponseLimitExceeded)
		}
		if jsonvalue.Depth(body) > maximumDepth {
			return nil, fmt.Errorf("%w: ODP supporting document exceeds its nesting-depth limit", ErrResponseLimitExceeded)
		}
		document, err := decodeSupportingJSON(body)
		if err != nil {
			return nil, err
		}
		if !allowStorage {
			return document, nil
		}
		if cacheable(http.MethodGet, response.Header, identity.Scope, fallback) {
			now := time.Now()
			record = CacheRecord{
				RedirectExpiresAt: record.RedirectExpiresAt, FinalMethod: http.MethodGet,
				Body: body, ETag: response.Header.Get("ETag"), ExpiresAt: expiry(response.Header, identity.Scope, fallback, now),
				FinalURL: current.String(), LastModified: response.Header.Get("Last-Modified"), Status: response.StatusCode, StoredAt: now,
			}
			if err := client.supportingCache.set(ctx, identity, record); err != nil {
				return nil, err
			}
		} else if err := client.supportingCache.delete(ctx, identity); err != nil {
			return nil, err
		}
		return document, nil
	}
}

func decodeSupportingJSON(body []byte) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	var document map[string]any
	if err := decoder.Decode(&document); err != nil || document == nil {
		return nil, errors.New("ODP supporting document must be a JSON object")
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		return nil, errors.New("ODP supporting document must contain one JSON value")
	}
	return document, nil
}
