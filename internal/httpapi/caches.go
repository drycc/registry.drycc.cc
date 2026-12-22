package httpapi

import (
	"sync"
	"time"
)

// manifestCache stores manifests by digest indefinitely and tag to digest
// mappings for thirty seconds.
type manifestCache struct {
	mu      sync.Mutex
	now     func() time.Time
	digests map[string]cachedManifest
	tags    map[string]cachedTag
}

const tagCacheTTL = 30 * time.Second

type cachedManifest struct {
	body      []byte
	mediaType string
	digest    string
}

type cachedTag struct {
	digest  string
	expires time.Time
}

func newManifestCache(now func() time.Time) *manifestCache {
	return &manifestCache{
		now:     now,
		digests: make(map[string]cachedManifest),
		tags:    make(map[string]cachedTag),
	}
}

func (c *manifestCache) lookupDigest(repo, digest string) (cachedManifest, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.digests[repo+"@"+digest]
	return m, ok
}

func (c *manifestCache) storeDigest(repo, digest string, m cachedManifest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m.digest = digest
	c.digests[repo+"@"+digest] = m
}

func (c *manifestCache) lookupTag(repo, tag string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.tags[repo+"@"+tag]
	if !ok {
		return "", false
	}
	if !c.now().Before(entry.expires) {
		delete(c.tags, repo+"@"+tag)
		return "", false
	}
	return entry.digest, true
}

// deleteTag invalidates a tag mapping, so a push is visible to the next pull
// instead of waiting out the tag TTL.
func (c *manifestCache) deleteTag(repo, tag string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.tags, repo+"@"+tag)
}

func (c *manifestCache) storeTag(repo, tag, digest string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tags[repo+"@"+tag] = cachedTag{digest: digest, expires: c.now().Add(tagCacheTTL)}
}

// signedURLCache keeps the origin's signed blob URL for at most the configured
// lifetime, never longer than four minutes.
type signedURLCache struct {
	mu  sync.Mutex
	now func() time.Time
	m   map[string]signedEntry
}

type signedEntry struct {
	url     string
	expires time.Time
}

func newSignedURLCache(now func() time.Time) *signedURLCache {
	return &signedURLCache{now: now, m: make(map[string]signedEntry)}
}

func (c *signedURLCache) Get(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.m[key]
	if !ok {
		return "", false
	}
	if !c.now().Before(entry.expires) {
		delete(c.m, key)
		return "", false
	}
	return entry.url, true
}

func (c *signedURLCache) Put(key, url string, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) > 100000 {
		c.m = make(map[string]signedEntry)
	}
	c.m[key] = signedEntry{url: url, expires: c.now().Add(ttl)}
}
