package registry

import "container/list"

// defaultCacheBytes bounds the chart cache when the Client names no bound:
// the platform's charts are a few hundred KiB each, so this holds hundreds,
// while a caller reading chart after chart cannot grow the server's memory
// past it.
const defaultCacheBytes = 128 << 20

// chartCache keeps unpacked charts by key, least recently read first out,
// within a bound on the size of their files. Not safe for concurrent use.
type chartCache struct {
	order *list.List // of *cacheEntry, most recently read at the front
	byKey map[string]*list.Element
	bytes int64
}

type cacheEntry struct {
	key   string
	chart *Chart
	size  int64
}

// size is a chart's weight in the cache: the bytes of its files.
func size(c *Chart) int64 {
	var n int64
	for name, data := range c.Files {
		n += int64(len(name) + len(data))
	}
	return n
}

// get is the chart of key, nil when not cached; it becomes the most
// recently read.
func (c *chartCache) get(key string) *Chart {
	if c.byKey == nil {
		return nil
	}
	e, ok := c.byKey[key]
	if !ok {
		return nil
	}
	c.order.MoveToFront(e)
	return e.Value.(*cacheEntry).chart
}

// put keeps chart under key and evicts the least recently read charts until
// the cache is within limit. A chart larger than limit is not kept.
func (c *chartCache) put(key string, chart *Chart, limit int64) {
	n := size(chart)
	if n > limit {
		return
	}
	if c.byKey == nil {
		c.byKey = map[string]*list.Element{}
		c.order = list.New()
	}
	if e, ok := c.byKey[key]; ok {
		c.order.MoveToFront(e)
		return
	}
	c.byKey[key] = c.order.PushFront(&cacheEntry{key: key, chart: chart, size: n})
	c.bytes += n
	for c.bytes > limit {
		oldest := c.order.Back()
		entry := oldest.Value.(*cacheEntry)
		c.order.Remove(oldest)
		delete(c.byKey, entry.key)
		c.bytes -= entry.size
	}
}

// len is the number of charts cached.
func (c *chartCache) len() int { return len(c.byKey) }
