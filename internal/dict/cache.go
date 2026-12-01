package dict

import (
	"container/list"
	"sort"
)

// cacheEntry 是 LRU 里的一组成员。
type cacheEntry struct {
	name  string
	group Group
	stamp stamp
}

// lru 是容量受限的"按需加载"缓存。
//
// 设计目标：多成员场景下分组数量会持续增长，不可能把所有分组常驻内存；
// 因此只有被请求到的分组才会被读入，超出容量时按 LRU 淘汰。
type lru struct {
	capacity int
	ll       *list.List
	items    map[string]*list.Element
}

func newLRU(capacity int) *lru {
	if capacity <= 0 {
		capacity = 1
	}
	return &lru{
		capacity: capacity,
		ll:       list.New(),
		items:    make(map[string]*list.Element, capacity),
	}
}

// get 命中时把元素移到队首并返回；未命中返回 nil。
func (c *lru) get(name string) *cacheEntry {
	el, ok := c.items[name]
	if !ok {
		return nil
	}
	c.ll.MoveToFront(el)
	return el.Value.(*cacheEntry)
}

// put 写入/更新，返回被淘汰的分组名（无淘汰时为空串）。
func (c *lru) put(e *cacheEntry) (evicted string) {
	if el, ok := c.items[e.name]; ok {
		el.Value = e
		c.ll.MoveToFront(el)
		return ""
	}
	c.items[e.name] = c.ll.PushFront(e)
	if c.ll.Len() <= c.capacity {
		return ""
	}
	if last := c.ll.Back(); last != nil {
		c.ll.Remove(last)
		old := last.Value.(*cacheEntry)
		delete(c.items, old.name)
		return old.name
	}
	return ""
}

func (c *lru) remove(name string) bool {
	el, ok := c.items[name]
	if !ok {
		return false
	}
	c.ll.Remove(el)
	delete(c.items, name)
	return true
}

func (c *lru) has(name string) bool {
	_, ok := c.items[name]
	return ok
}

func (c *lru) len() int { return c.ll.Len() }

// names 返回当前缓存中的分组名（已排序，便于稳定输出）。
func (c *lru) names() []string {
	out := make([]string, 0, len(c.items))
	for name := range c.items {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
