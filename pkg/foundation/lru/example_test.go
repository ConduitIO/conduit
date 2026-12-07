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

package lru_test

import (
	"fmt"

	"github.com/conduitio/conduit/pkg/foundation/lru"
)

// A Cache holds at most its capacity. When it is full, the entry used least
// recently is the one evicted, and reading an entry counts as using it.
func ExampleCache() {
	c := lru.New[string, int](2)
	c.Set("a", 1)
	c.Set("b", 2)

	c.Get("a")    // a is now more recently used than b
	c.Set("c", 3) // over capacity: b, the least recently used, is evicted

	_, hasA := c.Get("a")
	_, hasB := c.Get("b")
	_, hasC := c.Get("c")
	fmt.Println(hasA, hasB, hasC, c.Len())
	// Output: true false true 2
}
