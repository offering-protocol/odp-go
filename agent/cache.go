package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"
)

// CacheResource is the kind of representation, independent of its request URL or method.
type CacheResource string

const (
	CacheActionRequestSchema    CacheResource = "action-request-schema"
	CacheAttributeSchema        CacheResource = "attribute-schema"
	CacheCollection             CacheResource = "collection"
	CacheCollectionContinuation CacheResource = "collection-continuation"
	CacheCollectionList         CacheResource = "collection-list"
	CacheCollectionSearch       CacheResource = "collection-search"
	CacheFilterDefinitions      CacheResource = "filter-definitions"
	CacheOffering               CacheResource = "offering"
	CacheOfferingContinuation   CacheResource = "offering-continuation"
	CacheOfferingList           CacheResource = "offering-list"
	CacheOfferingSearch         CacheResource = "offering-search"
	CacheOpenAPIDocument        CacheResource = "openapi-document"
	CacheServiceDocument        CacheResource = "service-document"
	CacheSortDefinitions        CacheResource = "sort-definitions"
)

// CacheScope is an access context. Its zero value is anonymous; non-empty partitions are opaque.
type CacheScope struct {
	Partition string
}

// CacheRequest describes one cached representation. Key is the SDK-generated storage identity.
type CacheRequest struct {
	Key      string
	Resource CacheResource
	Scope    CacheScope
}

// ScopedCache is a cache adapter that receives typed resource and access context.
// The client still owns HTTP freshness and revalidation.
type ScopedCache interface {
	Delete(context.Context, CacheRequest) error
	Get(context.Context, CacheRequest) (CacheRecord, bool, error)
	Set(context.Context, CacheRequest, CacheRecord) error
}

type cacheBackend struct {
	legacy Cache
	scoped ScopedCache
}

func (cache cacheBackend) enabled() bool { return cache.legacy != nil || cache.scoped != nil }

func (cache cacheBackend) get(ctx context.Context, identity CacheRequest) (CacheRecord, bool, error) {
	if identity.Key == "" {
		return CacheRecord{}, false, nil
	}
	if cache.scoped != nil {
		return cache.scoped.Get(ctx, identity)
	}
	if cache.legacy != nil {
		return cache.legacy.Get(ctx, identity.Key)
	}
	return CacheRecord{}, false, nil
}

func (cache cacheBackend) delete(ctx context.Context, identity CacheRequest) error {
	if cache.scoped != nil {
		return cache.scoped.Delete(ctx, identity)
	}
	if cache.legacy != nil {
		return cache.legacy.Delete(ctx, identity.Key)
	}
	return nil
}

func (cache cacheBackend) set(ctx context.Context, identity CacheRequest, record CacheRecord) error {
	if cache.scoped != nil {
		return cache.scoped.Set(ctx, identity, record)
	}
	if cache.legacy != nil {
		return cache.legacy.Set(ctx, identity.Key, record)
	}
	return nil
}

func cacheScope(kind, label string) CacheScope {
	return CacheScope{Partition: cacheDigest([]string{kind, label})}
}

func cacheIdentity(scope CacheScope, resource CacheResource, local bool, method, target, variant string, body []byte, fallback time.Duration) CacheRequest {
	bodyHash := ""
	if body != nil {
		digest := sha256.Sum256(body)
		bodyHash = hex.EncodeToString(digest[:])
	}
	return CacheRequest{
		Key:      cacheDigest([]any{scope.Partition, resource, local, method, target, variant, bodyHash, fallback}),
		Resource: resource,
		Scope:    scope,
	}
}

func cacheDigest(fields any) string {
	encoded, _ := json.Marshal(fields)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

type MemoryCache struct {
	mutex   sync.RWMutex
	records map[string]CacheRecord
}

func NewMemoryCache() *MemoryCache {
	return &MemoryCache{records: make(map[string]CacheRecord)}
}

func (cache *MemoryCache) Delete(_ context.Context, key string) error {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	delete(cache.records, key)
	return nil
}

func (cache *MemoryCache) Get(_ context.Context, key string) (CacheRecord, bool, error) {
	cache.mutex.RLock()
	defer cache.mutex.RUnlock()
	record, ok := cache.records[key]
	if !ok {
		return CacheRecord{}, false, nil
	}
	record.Body = append([]byte(nil), record.Body...)
	return record, true, nil
}

func (cache *MemoryCache) Set(_ context.Context, key string, record CacheRecord) error {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	record.Body = append([]byte(nil), record.Body...)
	cache.records[key] = record
	return nil
}
