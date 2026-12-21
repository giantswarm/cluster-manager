package registry

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func chartOf(n int) *Chart {
	return &Chart{Files: map[string][]byte{"v": []byte(strings.Repeat("x", n-1))}}
}

// TestChartCacheIsBounded: the least recently read chart goes first once the
// files outgrow the bound; one larger than the bound is never kept.
func TestChartCacheIsBounded(t *testing.T) {
	var c chartCache
	c.put("a", chartOf(40), 100)
	c.put("b", chartOf(40), 100)
	assert.NotNil(t, c.get("a"), "a read again: b is now the oldest")
	c.put("c", chartOf(40), 100)
	assert.Nil(t, c.get("b"), "evicted")
	assert.NotNil(t, c.get("a"))
	assert.NotNil(t, c.get("c"))
	assert.Equal(t, int64(80), c.bytes)

	c.put("huge", chartOf(101), 100)
	assert.Nil(t, c.get("huge"))
	assert.Equal(t, 2, c.len())
}
