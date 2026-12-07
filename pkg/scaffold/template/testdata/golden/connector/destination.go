package widget

import (
	"context"
	"fmt"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-connector-sdk"
)

type Destination struct {
	sdk.UnimplementedDestination

	config DestinationConfig
	// store is the in-memory stand-in for the system the destination writes
	// to, see store.go. Replace it with your client.
	store *Store
}

type DestinationConfig struct {
	sdk.DefaultDestinationMiddleware
	// Config includes parameters that are the same in the source and destination.
	Config
	// DestinationConfigParam must be either yes or no (defaults to yes).
	DestinationConfigParam string `validate:"inclusion=yes|no" default:"yes"`
}

func (s *DestinationConfig) Validate(context.Context) error {
	// Custom validation or parsing should be implemented here.
	return nil
}

func NewDestination() sdk.Destination {
	// Create Destination and wrap it in the default middleware.
	return sdk.DestinationWithMiddleware(&Destination{})
}

func (d *Destination) Config() sdk.DestinationConfig {
	return &d.config
}

func (d *Destination) Open(_ context.Context) error {
	// Open is called after Configure to signal the plugin it can prepare to
	// start writing records. If needed, the plugin should open connections in
	// this function.
	d.store = GetStore(d.config.Store)
	return nil
}

func (d *Destination) Write(_ context.Context, recs []opencdc.Record) (int, error) {
	// Write writes len(r) records from r to the destination right away without
	// caching. It should return the number of records written from r
	// (0 <= n <= len(r)) and any error encountered that caused the write to
	// stop early. Write must return a non-nil error if it returns n < len(r).
	// Records are acked to the source only after Write returns, so they must
	// be durably stored by then.
	// Count only what is stored: the SDK acks recs[:n] and nacks the rest, so
	// reporting a record that was not written acks it upstream (acceptance
	// case DST-12).
	for i, rec := range recs {
		if err := validate(rec); err != nil {
			return i, err
		}
		d.store.Append(rec)
	}
	return len(recs), nil
}

// UnwritableMetadataKey marks a record the destination refuses to write. It
// stands in for whatever your system rejects (a missing required field, an
// unresolvable target) so that the acceptance suite can check the count Write
// reports. Replace validate with your real checks and have the acceptance
// driver's GeneratePoisonRecord produce a record that fails them.
const UnwritableMetadataKey = "unwritable"

func validate(rec opencdc.Record) error {
	if _, ok := rec.Metadata[UnwritableMetadataKey]; ok {
		return fmt.Errorf("record %q has metadata %q: refused", rec.Position, UnwritableMetadataKey)
	}
	return nil
}

func (d *Destination) Teardown(_ context.Context) error {
	// Teardown signals to the plugin that all records were written and there
	// will be no more calls to any other function. After Teardown returns, the
	// plugin should be ready for a graceful shutdown.
	return nil
}
