package hubforge

import (
	"bytes"
	"container/list"
	"slices"
	"sync"
)

const (
	// maxETagCacheEntries caps the number of cached GET responses per Client.
	maxETagCacheEntries = 512
	// maxETagEntryBytes caps one cached response body (1 MiB).
	maxETagEntryBytes = 1 << 20
)

type etagEntry struct {
	url  string
	etag string
	body []byte
	link []string
}

// etagCache is a bounded, concurrency-safe LRU map from GET URL to its last
// ETag, response body and Link header values, used for If-None-Match
// conditional requests (304 Not Modified does not count against GitHub's
// primary rate limit).
type etagCache struct {
	mu      sync.Mutex
	max     int
	entries map[string]*list.Element
	order   *list.List // front = most recently used
}

func newETagCache(maxEntries int) *etagCache {
	if maxEntries <= 0 {
		maxEntries = maxETagCacheEntries
	}
	return &etagCache{
		max:     maxEntries,
		entries: make(map[string]*list.Element),
		order:   list.New(),
	}
}

func (c *etagCache) get(u string) (etagEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[u]
	if !ok {
		return etagEntry{}, false
	}
	c.order.MoveToFront(el)
	e := el.Value.(*etagEntry)
	return etagEntry{
		url:  e.url,
		etag: e.etag,
		body: e.body,
		link: slices.Clone(e.link),
	}, true
}

func (c *etagCache) put(u, etag string, body []byte, link []string) {
	if etag == "" || len(body) > maxETagEntryBytes {
		c.delete(u)
		return
	}
	bodyCopy := bytes.Clone(body)
	linkCopy := slices.Clone(link)
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[u]; ok {
		e := el.Value.(*etagEntry)
		e.etag = etag
		e.body = bodyCopy
		e.link = linkCopy
		c.order.MoveToFront(el)
		return
	}
	el := c.order.PushFront(&etagEntry{
		url:  u,
		etag: etag,
		body: bodyCopy,
		link: linkCopy,
	})
	c.entries[u] = el
	for c.order.Len() > c.max {
		back := c.order.Back()
		if back == nil {
			break
		}
		c.order.Remove(back)
		delete(c.entries, back.Value.(*etagEntry).url)
	}
}

func (c *etagCache) delete(u string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[u]; ok {
		c.order.Remove(el)
		delete(c.entries, u)
	}
}
