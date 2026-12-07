package widget

import (
	"context"
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/matryer/is"
)

// Write must report only the records it stored: the SDK acks recs[:n], so a
// higher count acks records that were never written.
func TestDestination_Write_CountsOnlyStoredRecords(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	const store = "TestDestination_Write_CountsOnlyStoredRecords"
	ResetStore(store)

	d := &Destination{}
	d.config.Store = store
	is.NoErr(d.Open(ctx))

	recs := []opencdc.Record{
		{Position: opencdc.Position("a")},
		{Position: opencdc.Position("b"), Metadata: opencdc.Metadata{UnwritableMetadataKey: "true"}},
		{Position: opencdc.Position("c")},
	}
	n, err := d.Write(ctx, recs)
	is.True(err != nil)
	is.Equal(n, 1)
	is.Equal(GetStore(store).Len(), 1)
}
