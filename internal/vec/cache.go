package vec

import (
	"container/list"
	"sync"
)

// cacheBytes is what one copy of a service keeps of all collections together.
const cacheBytes = 32 << 20

// Cache keeps what was read of files that never change: the description of a collection, and the hashes of the ids of
// a segment. No id, text, tag or vector is in it. An entry is named by its space and its object, so nobody gets one
// of another space. The least recently used goes first. The zero value is an empty one.
type Cache struct {
	mu    sync.Mutex
	most  int64 // 0 means cacheBytes
	used  int64
	order list.List // of *entry, the last used in front
	by    map[string]*list.Element
}

type entry struct {
	name  string
	value any
	cost  int64
}

// Forget empties it.
func (c *Cache) Forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.order.Init()
	c.by, c.used = nil, 0
}

func (c *Cache) get(name string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.by[name]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(e)
	return e.Value.(*entry).value, true
}

func (c *Cache) put(name string, value any, cost int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	most := c.most
	if most == 0 {
		most = cacheBytes
	}
	cost += int64(len(name)) + 200 // of the entry itself
	if _, ok := c.by[name]; ok || cost > most {
		return
	}
	if c.by == nil {
		c.by = map[string]*list.Element{}
	}
	c.by[name] = c.order.PushFront(&entry{name, value, cost})
	for c.used += cost; c.used > most; {
		last := c.order.Back()
		old := c.order.Remove(last).(*entry)
		delete(c.by, old.name)
		c.used -= old.cost
	}
}
