// Copyright © 2023 Meroxa, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package lru is a fixed-capacity least-recently-used map. It exists because
// the go-cache package the schema registry client uses bounds entries by age
// only, so a key space that churns (topics, subjects) would grow without end.
package lru

import "container/list"

// Cache is a least-recently-used map holding at most the capacity it was made
// with. It is not safe for concurrent use; callers guard it with their own
// lock.
type Cache[K comparable, V any] struct {
	capacity int
	order    *list.List // front is most recently used
	items    map[K]*list.Element
}

type item[K comparable, V any] struct {
	key K
	val V
}

// New returns a Cache holding at most capacity entries. A capacity below 1 is
// treated as 1, so a Cache is never unbounded and never useless.
func New[K comparable, V any](capacity int) *Cache[K, V] {
	if capacity < 1 {
		capacity = 1
	}
	return &Cache[K, V]{capacity: capacity, order: list.New(), items: make(map[K]*list.Element)}
}

// Get returns the value for k and marks it most recently used.
func (c *Cache[K, V]) Get(k K) (V, bool) {
	el, ok := c.items[k]
	if !ok {
		var zero V
		return zero, false
	}
	c.order.MoveToFront(el)
	return el.Value.(*item[K, V]).val, true //nolint:forcetypeassert // only *item is stored
}

// Set stores v under k, marks it most recently used, and evicts the least
// recently used entries beyond the capacity.
func (c *Cache[K, V]) Set(k K, v V) {
	if el, ok := c.items[k]; ok {
		el.Value.(*item[K, V]).val = v //nolint:forcetypeassert // only *item is stored
		c.order.MoveToFront(el)
		return
	}
	c.items[k] = c.order.PushFront(&item[K, V]{key: k, val: v})
	for c.order.Len() > c.capacity {
		last := c.order.Back()
		c.order.Remove(last)
		delete(c.items, last.Value.(*item[K, V]).key) //nolint:forcetypeassert // only *item is stored
	}
}

// Len returns the number of entries held.
func (c *Cache[K, V]) Len() int { return c.order.Len() }
