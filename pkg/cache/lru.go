package cache

import (
	"container/list"
	"sync"
	"time"
)

// entry is one cached value. scope names the budget the entry is charged to
// (a database schema); scoped budgets let one schema be capped without giving
// each its own cache. elem is the entry's link in the global recency list, and
// scoped is its link in its own budget's list.
type entry struct {
	key    uint64
	scope  string
	val    any
	exp    time.Time
	elem   *list.Element
	scoped *list.Element
}

// LRU is one cache for the whole process. Its global bound is max entries;
// every scope may carry a smaller bound of its own via SetScopeLimit, enforced
// independently so one busy schema cannot evict another's working set. An
// entry belongs to exactly one scope.
type LRU struct {
	mu     sync.Mutex
	m      map[uint64]*entry
	l      *list.List
	max    int
	scopes map[string]*scopeState
}

type scopeState struct {
	limit int
	l     *list.List
}

func New(max int) *LRU {
	if max <= 0 {
		max = 1000
	}
	return &LRU{m: make(map[uint64]*entry, max), l: list.New(), max: max, scopes: map[string]*scopeState{}}
}

// SetScopeLimit bounds how many entries one scope may hold. A limit of 0
// removes the scope's own bound, leaving only the global one.
func (c *LRU) SetScopeLimit(scope string, limit int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if limit <= 0 {
		if st, ok := c.scopes[scope]; ok {
			for st.l.Len() > 0 {
				c.remove(st.l.Back().Value.(*entry))
			}
			delete(c.scopes, scope)
		}
		return
	}
	st, ok := c.scopes[scope]
	if !ok {
		st = &scopeState{l: list.New()}
		c.scopes[scope] = st
	}
	st.limit = limit
	c.enforceScope(scope)
}

func (c *LRU) Get(key uint64) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(e.exp) {
		c.remove(e)
		return nil, false
	}
	c.l.MoveToFront(e.elem)
	if st, ok := c.scopes[e.scope]; ok && e.scoped != nil {
		st.l.MoveToFront(e.scoped)
	}
	return e.val, true
}

func (c *LRU) Put(key uint64, val any, ttl time.Duration) {
	c.PutScoped(key, "", val, ttl)
}

// PutScoped stores val under the given scope. Overwriting a key under a
// different scope re-files it.
func (c *LRU) PutScoped(key uint64, scope string, val any, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	exp := time.Now().Add(ttl)
	if e, ok := c.m[key]; ok {
		if e.scope != scope {
			c.detach(e)
			e.scope = scope
			c.attach(e)
		}
		e.val = val
		e.exp = exp
		c.l.MoveToFront(e.elem)
		if st, ok := c.scopes[e.scope]; ok && e.scoped != nil {
			st.l.MoveToFront(e.scoped)
		}
		c.enforceScope(e.scope)
		return
	}
	e := &entry{key: key, scope: scope, val: val, exp: exp}
	e.elem = c.l.PushFront(e)
	c.m[key] = e
	c.attach(e)
	c.enforceScope(scope)
	for len(c.m) > c.max {
		back := c.l.Back()
		if back == nil {
			break
		}
		c.remove(back.Value.(*entry))
	}
}

func (c *LRU) attach(e *entry) {
	if st, ok := c.scopes[e.scope]; ok {
		e.scoped = st.l.PushFront(e)
	}
}

func (c *LRU) detach(e *entry) {
	if e.scoped != nil {
		if st, ok := c.scopes[e.scope]; ok {
			st.l.Remove(e.scoped)
		}
		e.scoped = nil
	}
}

func (c *LRU) enforceScope(scope string) {
	st, ok := c.scopes[scope]
	if !ok || st.limit <= 0 {
		return
	}
	for st.l.Len() > st.limit {
		back := st.l.Back()
		if back == nil {
			return
		}
		c.remove(back.Value.(*entry))
	}
}

func (c *LRU) remove(e *entry) {
	delete(c.m, e.key)
	if e.elem != nil {
		c.l.Remove(e.elem)
		e.elem = nil
	}
	c.detach(e)
}
