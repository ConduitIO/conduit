package widget

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-connector-sdk"
)

// errInvalidPosition is returned by Open for a position this source did not
// produce.
var errInvalidPosition = errors.New("invalid position")

type Source struct {
	sdk.UnimplementedSource

	config SourceConfig
	// store is the in-memory stand-in for the system the source reads from,
	// see store.go. Replace it with your client.
	store *Store
	// next is the offset of the next record to read. The position of a record
	// is the offset after it, so resuming from a position continues right
	// after the last record that was acked.
	next int
}

type SourceConfig struct {
	sdk.DefaultSourceMiddleware
	// Config includes parameters that are the same in the source and destination.
	Config
	// SourceConfigParam must be provided by the user.
	SourceConfigParam string `json:"sourceConfigParam" validate:"required"`
}

func (s *SourceConfig) Validate(context.Context) error {
	// Custom validation or parsing should be implemented here.
	return nil
}

func NewSource() sdk.Source {
	// Create Source and wrap it in the default middleware.
	return sdk.SourceWithMiddleware(&Source{})
}

func (s *Source) Config() sdk.SourceConfig {
	return &s.config
}

func (s *Source) Open(_ context.Context, pos opencdc.Position) error {
	// Open is called after Configure to signal the plugin it can prepare to
	// start producing records. If needed, the plugin should open connections in
	// this function. The position parameter will contain the position of the
	// last record that was successfully processed, Source should therefore
	// start producing records after this position. The context passed to Open
	// will be cancelled once the plugin receives a stop signal from Conduit.
	s.store = GetStore(s.config.Store)
	if pos != nil {
		// Fail instead of guessing: starting over would redeliver everything,
		// skipping ahead would lose records.
		n, err := strconv.Atoi(string(pos))
		if err != nil || n < 0 {
			return fmt.Errorf("%w %q: expected a non-negative number", errInvalidPosition, pos)
		}
		// Fail closed on a position the store cannot have produced. After a
		// restart with a new or replaced store, resuming from N would wait and
		// then deliver from offset N, silently skipping the first N new
		// records. A real connector must detect the equivalent: a dropped
		// replication slot, a truncated topic, a restored snapshot.
		if n > s.store.Len() {
			return fmt.Errorf("%w %q: past the end of the store (%d records); it was reset or replaced", errInvalidPosition, pos, s.store.Len())
		}
		s.next = n
	}
	return nil
}

func (s *Source) Read(context.Context) (opencdc.Record, error) {
	// Read returns a new record, or sdk.ErrBackoffRetry if there is none yet,
	// in which case the SDK waits and calls Read again. The SDK also provides
	// ReadN, which returns a batch, if your system can produce records faster
	// that way.
	rec, ok := s.store.at(s.next)
	if !ok {
		return opencdc.Record{}, sdk.ErrBackoffRetry
	}
	s.next++
	rec.Position = opencdc.Position(strconv.Itoa(s.next))
	return rec, nil
}

func (s *Source) Ack(_ context.Context, _ opencdc.Position) error {
	// Ack signals to the implementation that the record with the supplied
	// position was successfully processed. This method might be called after
	// the context of Read is already cancelled, since there might be
	// outstanding acks that need to be delivered. When Teardown is called it is
	// guaranteed there won't be any more calls to Ack.
	// Ack can be called concurrently with Read.
	// The in-memory store is not consumed, so there is nothing to do here. A
	// real source commits or releases upstream here, after the destination has
	// confirmed the write, and never in Read: acknowledging upstream earlier
	// loses records on a crash.
	return nil
}

func (s *Source) Teardown(_ context.Context) error {
	// Teardown signals to the plugin that there will be no more calls to any
	// other function. After Teardown returns, the plugin should be ready for a
	// graceful shutdown.
	return nil
}
