package agent

import (
	"encoding/hex"
	"testing"
)

func TestCacheKeyHashesRequestBody(t *testing.T) {
	body := []byte(`{"query":"private catalog search"}`)
	key := cacheIdentity(cacheScope("catalog", "principal-1"), CacheOfferingSearch, false, "POST", "https://service.example/odp/offerings/search", "en", body, 0).Key
	if digest, err := hex.DecodeString(key); err != nil || len(digest) != 32 {
		t.Fatalf("cache key = %q", key)
	}
	other := cacheIdentity(cacheScope("catalog", "principal-2"), CacheOfferingSearch, false, "POST", "https://service.example/odp/offerings/search", "en", body, 0).Key
	if key == other {
		t.Fatal("cache partitions produced the same key")
	}
}
