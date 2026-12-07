package widget

import (
	"context"
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/matryer/is"
)

// A persisted position the store cannot have produced must stop the source
// instead of silently skipping the first records written after a reset.
func TestSource_Open_PositionPastEndOfStore(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	const store = "TestSource_Open_PositionPastEndOfStore"
	ResetStore(store)
	GetStore(store).Append(opencdc.Record{Position: opencdc.Position("1")})

	open := func(pos opencdc.Position) error {
		s := &Source{}
		s.config.Store = store
		return s.Open(ctx, pos)
	}

	is.NoErr(open(opencdc.Position("1"))) // right after the last record
	is.True(open(opencdc.Position("2")) != nil)
	is.True(open(opencdc.Position("-1")) != nil)
	is.True(open(opencdc.Position("abc")) != nil)
}
