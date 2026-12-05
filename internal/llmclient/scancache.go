package llmclient

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/samestrin/atcr/internal/log"
	"github.com/samestrin/atcr/internal/payload"
)

// ScanCache holds the secret scan of each text Chat has scanned without error,
// keyed by the text itself, so a caller that re-sends the same messages under
// redact (the fanout tool loop, whose history keeps the original strings) scans
// each one once instead of on every call. It holds hits, never redacted text:
// each call still redacts from the caller's strings. A scan that failed is not
// stored, so the next call scans again. At most max texts are stored; storing
// one more evicts the oldest stored text, which is scanned again when next
// sent, and the first eviction is logged once. A max of zero or less stores
// nothing. Safe for concurrent use; a nil *ScanCache caches nothing.
type ScanCache struct {
	mu     sync.Mutex
	max    int
	hits   map[string][]payload.SecretHit
	order  []string // the keys of hits, oldest first
	warned bool     // the first eviction has been logged
}

// NewScanCache returns a ScanCache that stores at most max texts.
func NewScanCache(max int) *ScanCache {
	return &ScanCache{max: max, hits: map[string][]payload.SecretHit{}}
}

// scan returns text's hits from the cache, or from scanSecrets, storing them
// when the scan succeeded. The returned slice is always the caller's own: a
// cached hit is cloned on the way out and a fresh scan is cloned on the way in,
// so the stored slice is never handed out. A caller that mutates its hits — or
// shares one cache across concurrent calls — cannot corrupt the stored scan or
// race another caller on the backing array.
func (c *ScanCache) scan(ctx context.Context, text string) ([]payload.SecretHit, error) {
	if c == nil {
		return scanSecrets(ctx, text, nil)
	}
	c.mu.Lock()
	hits, ok := c.hits[text]
	c.mu.Unlock()
	if ok {
		return slices.Clone(hits), nil
	}
	hits, err := scanSecrets(ctx, text, nil)
	if err != nil {
		return hits, err
	}
	c.mu.Lock()
	warn := c.store(text, slices.Clone(hits))
	c.mu.Unlock()
	if warn {
		// Names only the bound, never a text, which may hold a secret.
		log.FromContext(ctx).Warn(fmt.Sprintf("secret_guard: scan cache is full at %d texts; evicting the oldest, which is scanned again when next sent", c.max))
	}
	return hits, nil
}

// store adds text's hits, evicting the oldest stored text when the cache is
// full, and reports whether this was the first eviction. c.mu must be held.
func (c *ScanCache) store(text string, hits []payload.SecretHit) bool {
	if c.max <= 0 {
		return false
	}
	if _, ok := c.hits[text]; ok {
		// A concurrent caller stored it between our lookup and our scan.
		return false
	}
	first := false
	if len(c.hits) >= c.max {
		delete(c.hits, c.order[0])
		c.order[0] = ""
		c.order = c.order[1:]
		first, c.warned = !c.warned, true
	}
	c.hits[text] = hits
	c.order = append(c.order, text)
	return first
}
