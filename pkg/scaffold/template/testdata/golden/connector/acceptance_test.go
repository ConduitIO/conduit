package widget_test

import (
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/opencdc"
	widget "github.com/conduitio/conduit-connector-widget"
	sdk "github.com/conduitio/conduit-connector-sdk"
)

// TestAcceptanceV2 runs acceptance suite v2, the bar for a connector to be
// listed as certified in the registry, against the connector and the in-memory
// store in store.go.
//
// Replace the driver's hooks with ones that reach your real system (write to
// the system the source reads, read back from the one the destination writes),
// and declare what your connector claims in Capabilities. A claim that is made
// is verified; the SDK's documentation lists them (docs/acceptance-tests-v2.md
// in the SDK module).
//
// To get the machine-readable report the registry reads:
//
//	CONDUIT_ACCEPTANCE_REPORT=acceptance-report.json go test -race -run TestAcceptanceV2 ./...
func TestAcceptanceV2(t *testing.T) {
	sdk.AcceptanceTestV2(t, &driver{
		ConfigurableAcceptanceTestDriver: sdk.ConfigurableAcceptanceTestDriver{
			Config: sdk.ConfigurableAcceptanceTestDriverConfig{
				Connector:    widget.Connector,
				ReadTimeout:  time.Second,
				WriteTimeout: time.Second,
				Capabilities: sdk.AcceptanceCapabilities{
					// The store is a plain list: replaying a write stores the
					// record twice.
					Destination: sdk.DestinationCapabilities{Idempotence: sdk.IdempotenceNo},
					// The store is not consumed, so a resumed source starts
					// exactly after the position it is given.
					Source:             sdk.SourceCapabilities{ExactResume: true},
					ThroughputDuration: 500 * time.Millisecond,
				},
			},
		},
	})
}

// driver gives every acceptance test its own store, so that tests cannot see
// each other's records, and connects the suite to that store.
type driver struct {
	sdk.ConfigurableAcceptanceTestDriver
}

func (d *driver) BeforeTest(t *testing.T) {
	t.Helper()
	widget.ResetStore(t.Name())
	d.ConfigurableAcceptanceTestDriver.BeforeTest(t)
}

// GeneratePoisonRecord gives the suite a record the destination refuses, so
// that DST-12 can check that Write counts only the records it stored. Without
// it the case is skipped and the report says the contract is unverified.
func (d *driver) GeneratePoisonRecord(t *testing.T, op opencdc.Operation) opencdc.Record {
	t.Helper()
	rec := d.GenerateRecord(t, op)
	rec.Metadata = opencdc.Metadata{widget.UnwritableMetadataKey: "true"}
	return rec
}

func (d *driver) SourceConfig(t *testing.T) config.Config {
	t.Helper()
	return config.Config{
		"store":             t.Name(),
		"sourceConfigParam": "test",
	}
}

func (d *driver) DestinationConfig(t *testing.T) config.Config {
	t.Helper()
	return config.Config{"store": t.Name()}
}

func (d *driver) WriteToSource(t *testing.T, recs []opencdc.Record) []opencdc.Record {
	t.Helper()
	widget.GetStore(t.Name()).Append(recs...)
	return recs
}

func (d *driver) ReadFromDestination(t *testing.T, _ []opencdc.Record) []opencdc.Record {
	t.Helper()
	return widget.GetStore(t.Name()).All()
}

// ReadAllFromDestination lets the suite see duplicates, which the replay cases
// need to tell at-least-once from lost records.
func (d *driver) ReadAllFromDestination(t *testing.T) []opencdc.Record {
	t.Helper()
	return widget.GetStore(t.Name()).All()
}
