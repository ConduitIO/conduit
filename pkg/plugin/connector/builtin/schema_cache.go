// Copyright © 2026 Meroxa, Inc.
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

package builtin

import (
	"context"
	"time"

	"github.com/conduitio/conduit-connector-protocol/pconnutils"
	"github.com/twmb/go-cache/cache"
)

// pluginSchemaCacheMaxAge matches the connector SDK's cachedSchemaService
// (conduit-connector-sdk schema/cached.go), which every standalone connector
// plugin runs with.
const pluginSchemaCacheMaxAge = 15 * time.Minute

// pluginSchemaCache gives one built-in connector plugin the schema lookup cache
// a standalone plugin already has.
//
// A standalone plugin reaches the registry through the SDK's package-level
// schema.Service, which the SDK wraps in a cache, so a schema it has fetched
// once is served from its own process for 15 minutes. A built-in plugin cannot
// use that cache: Conduit replaces schema.Service with scopedSchemaService so
// that each call reaches its own runtime's registry (#3088), and the router has
// no cache. Every record therefore paid a connector-token SHA-256, a lock
// on the registry and a store read, on the source's encode and again on the
// destination's decode. On the v0.21 CDC-parity file arm that was 11.45% of
// process CPU (results-aws/20261130T030331-profile-defaults-saturated,
// docs/design-documents/20261130-cdc-position-encoding-and-the-ack-path.md,
// item 2).
//
// The cache is per plugin instance, never per runtime or per process, which is
// the scope a standalone plugin's cache has: one connector's process. A
// response one connector loaded is never served to another, so no connector
// reads a schema it could not have fetched with its own token (invariant 6, and
// the scoping #3088 exists for). Only GetSchema is cached: it is what the SDK's
// encode and decode middleware call per record. CreateSchema is per relation in
// the connectors that matter and passes straight through. Errors are not
// cached, so a transient registry failure does not stick.
type pluginSchemaCache struct {
	next pconnutils.SchemaService
	get  *cache.Cache[pconnutils.GetSchemaRequest, pconnutils.GetSchemaResponse]
}

var _ pconnutils.SchemaService = (*pluginSchemaCache)(nil)

// newPluginSchemaCache wraps next, the owning runtime's schema service. A nil
// next stays nil, so a plugin dispensed without a schema scope keeps failing
// closed in scopedSchemaService rather than gaining an empty cache.
func newPluginSchemaCache(next pconnutils.SchemaService) pconnutils.SchemaService {
	if next == nil {
		return nil
	}
	return &pluginSchemaCache{
		next: next,
		get: cache.New[pconnutils.GetSchemaRequest, pconnutils.GetSchemaResponse](
			cache.MaxAge(pluginSchemaCacheMaxAge),
			cache.MaxErrorAge(0),
		),
	}
}

func (c *pluginSchemaCache) GetSchema(ctx context.Context, req pconnutils.GetSchemaRequest) (pconnutils.GetSchemaResponse, error) {
	resp, err, _ := c.get.Get(req, func() (pconnutils.GetSchemaResponse, error) {
		return c.next.GetSchema(ctx, req)
	})
	return resp, err //nolint:wrapcheck // the wrapped service's error, unchanged
}

func (c *pluginSchemaCache) CreateSchema(ctx context.Context, req pconnutils.CreateSchemaRequest) (pconnutils.CreateSchemaResponse, error) {
	return c.next.CreateSchema(ctx, req) //nolint:wrapcheck // passthrough
}
