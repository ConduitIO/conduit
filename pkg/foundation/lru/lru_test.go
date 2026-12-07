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

package lru

import (
	"testing"

	"github.com/matryer/is"
)

func TestCache_NeverExceedsCapacity(t *testing.T) {
	is := is.New(t)
	c := New[int, int](8)
	for i := range 1000 {
		c.Set(i, i)
		is.True(c.Len() <= 8)
	}
	is.Equal(c.Len(), 8)
}

// TestCache_EvictsLeastRecentlyUsed pins recency, not insertion order: a Get
// and a re-Set both protect an entry, and the one nobody touched goes first.
func TestCache_EvictsLeastRecentlyUsed(t *testing.T) {
	is := is.New(t)
	c := New[string, int](3)
	c.Set("a", 1)
	c.Set("b", 2)
	c.Set("c", 3)

	_, ok := c.Get("a") // a is now the most recently used; b is the oldest
	is.True(ok)
	c.Set("d", 4) // evicts b
	_, ok = c.Get("b")
	is.True(!ok)
	for _, k := range []string{"a", "c", "d"} {
		_, ok = c.Get(k)
		is.True(ok)
	}

	// order is now (most recent first) d, c, a... after the loop: d, c, a was
	// read as a, c, d so d is most recent and a the oldest
	c.Set("c", 30) // a re-Set refreshes recency and replaces the value
	c.Set("e", 5)  // evicts a, the least recently used
	_, ok = c.Get("a")
	is.True(!ok)
	v, ok := c.Get("c")
	is.True(ok)
	is.Equal(v, 30)
}

func TestCache_CapacityBelowOneIsOne(t *testing.T) {
	is := is.New(t)
	for _, n := range []int{0, -5} {
		c := New[string, int](n)
		c.Set("a", 1)
		c.Set("b", 2)
		is.Equal(c.Len(), 1)
		_, ok := c.Get("b")
		is.True(ok)
	}
}

func TestCache_GetMissAndSetExistingDoNotGrow(t *testing.T) {
	is := is.New(t)
	c := New[string, string](2)
	_, ok := c.Get("x")
	is.True(!ok)
	for range 10 {
		c.Set("k", "v")
	}
	is.Equal(c.Len(), 1)
}
