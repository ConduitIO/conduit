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
	"sync/atomic"
	"testing"

	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit-connector-protocol/pconnector/mock"
	"github.com/conduitio/conduit-connector-protocol/pconnutils"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// countingSchemaService counts the calls that reach it and fails GetSchema
// while fail is set.
type countingSchemaService struct {
	gets, creates atomic.Int32
	fail          atomic.Bool
}

var errRegistryDown = cerrors.New("registry down")

func (c *countingSchemaService) GetSchema(_ context.Context, req pconnutils.GetSchemaRequest) (pconnutils.GetSchemaResponse, error) {
	c.gets.Add(1)
	if c.fail.Load() {
		return pconnutils.GetSchemaResponse{}, errRegistryDown
	}
	resp := pconnutils.GetSchemaResponse{}
	resp.Schema.Subject = req.Subject
	resp.Schema.Version = req.Version
	return resp, nil
}

func (c *countingSchemaService) CreateSchema(_ context.Context, req pconnutils.CreateSchemaRequest) (pconnutils.CreateSchemaResponse, error) {
	c.creates.Add(1)
	resp := pconnutils.CreateSchemaResponse{}
	resp.Schema.Subject = req.Subject
	return resp, nil
}

func TestPluginSchemaCache_ServesRepeatedLookupsFromCache(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	next := &countingSchemaService{}
	c := newPluginSchemaCache(next)

	req := pconnutils.GetSchemaRequest{Subject: "s", Version: 3}
	for range 100 {
		resp, err := c.GetSchema(ctx, req)
		is.NoErr(err)
		is.Equal(resp.Schema.Subject, "s")
		is.Equal(resp.Schema.Version, 3)
	}
	is.Equal(next.gets.Load(), int32(1)) // one load, then hits

	// A different version is a different key.
	_, err := c.GetSchema(ctx, pconnutils.GetSchemaRequest{Subject: "s", Version: 4})
	is.NoErr(err)
	is.Equal(next.gets.Load(), int32(2))
}

func TestPluginSchemaCache_DoesNotCacheErrors(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	next := &countingSchemaService{}
	c := newPluginSchemaCache(next)
	req := pconnutils.GetSchemaRequest{Subject: "s", Version: 1}

	next.fail.Store(true)
	_, err := c.GetSchema(ctx, req)
	is.True(cerrors.Is(err, errRegistryDown)) // the wrapped error, unchanged

	// The registry recovers: the next lookup must reach it, not replay the
	// failure for the cache's lifetime.
	next.fail.Store(false)
	resp, err := c.GetSchema(ctx, req)
	is.NoErr(err)
	is.Equal(resp.Schema.Subject, "s")
	is.Equal(next.gets.Load(), int32(2))
}

func TestPluginSchemaCache_CreatePassesThrough(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	next := &countingSchemaService{}
	c := newPluginSchemaCache(next)

	for range 3 {
		_, err := c.CreateSchema(ctx, pconnutils.CreateSchemaRequest{Subject: "s"})
		is.NoErr(err)
	}
	is.Equal(next.creates.Load(), int32(3))
}

// TestPluginSchemaCache_NilStaysUnscoped: a plugin dispensed without a schema
// scope must keep failing closed in scopedSchemaService with the coded error,
// which needs a nil service in the context, not an empty cache.
func TestPluginSchemaCache_NilStaysUnscoped(t *testing.T) {
	is := is.New(t)
	is.True(newPluginSchemaCache(nil) == nil)
}

// TestDispenser_SchemaCacheIsPerPlugin is the scoping rule: a schema one
// dispensed plugin loaded is never served to another. Each DispenseSource and
// DispenseDestination gets its own cache, which is the scope a standalone
// plugin's SDK cache has (one process per connector), so no connector reads a
// schema through a lookup another connector's token made (invariant 6, #3088).
func TestDispenser_SchemaCacheIsPerPlugin(t *testing.T) {
	is := is.New(t)
	ctrl := gomock.NewController(t)
	next := &countingSchemaService{}

	d := NewDispenser(
		"mockPlugin",
		log.Nop(),
		func() pconnector.SpecifierPlugin { return nil },
		func() pconnector.SourcePlugin { return mock.NewSourcePlugin(ctrl) },
		func() pconnector.DestinationPlugin { return mock.NewDestinationPlugin(ctrl) },
	)
	d.schemaService = next

	srcA, err := d.DispenseSource()
	is.NoErr(err)
	srcB, err := d.DispenseSource()
	is.NoErr(err)
	dst, err := d.DispenseDestination()
	is.NoErr(err)

	svcs := []pconnutils.SchemaService{
		srcA.(*sourcePluginAdapter).schemaService,
		srcB.(*sourcePluginAdapter).schemaService,
		dst.(*destinationPluginAdapter).schemaService,
	}
	ctx := context.Background()
	req := pconnutils.GetSchemaRequest{Subject: "s", Version: 1}
	for i, svc := range svcs {
		_, ok := svc.(*pluginSchemaCache)
		is.True(ok) // every dispensed plugin is cached
		_, err := svc.GetSchema(ctx, req)
		is.NoErr(err)
		_, err = svc.GetSchema(ctx, req)
		is.NoErr(err)
		// One load per plugin: the second lookup hit that plugin's own cache,
		// and the first was not served from a sibling's.
		is.Equal(next.gets.Load(), int32(i+1))
	}
}
