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

// Package lru is a fixed-capacity least-recently-used map.
//
// It exists because the go-cache package the schema registry client uses bounds
// entries by age only, so a key space that churns (topics, subjects, schema
// descriptors) would grow memory without end. Callers that cache by such a key
// use this package to put a hard ceiling on the entry count.
//
// # Core type
//
// [Cache] is generic over a comparable key and any value. [New] sets the
// capacity; a capacity below 1 is treated as 1, so a Cache is never unbounded.
//
// # Eviction semantics
//
// Recency is updated by [Cache.Get] (a hit) and [Cache.Set] (a new key or an
// overwrite). When a Set takes the cache past its capacity, the least recently
// used entries are removed until it fits, so the entry nobody touched for
// longest goes first, not the oldest inserted. A Get miss changes nothing.
// Eviction is silent: an evicted key is simply absent on its next Get, and
// callers must be able to rebuild the value (the registry caches re-fetch or
// re-register, which the registry answers with the same ID).
//
// # Concurrency
//
// A Cache is NOT safe for concurrent use, and Get mutates it (it reorders), so
// even read-only callers need exclusive access. Guard a Cache with a
// sync.Mutex, as the schema registry client and debezium.encode do.
//
// # Relationships
//
// Used by pkg/schemaregistry (the latest-schema cache) and by the
// debezium.encode built-in processor (its Avro schema cache).
package lru
