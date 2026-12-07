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

package kcrest

import (
	"context"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/goccy/go-json"
)

const (
	// storeVersion is the version of the record format this code reads and
	// writes. A reader that sees a higher version refuses the connector.
	storeVersion = 1
	keyPrefix    = "kcrest/v1/"
)

// ErrNotFound is returned by [Store.Get] for a name with no record.
var ErrNotFound = cerrors.New("kcrest: connector not found")

// Connector types as Kafka Connect reports them.
const (
	TypeSource = "source"
	TypeSink   = "sink"
)

// Requested states a client can ask for. The pipeline has one graceful stop,
// so the adapter records which of pause or stop was asked for.
const (
	StateRunning = "RUNNING"
	StatePaused  = "PAUSED"
	StateStopped = "STOPPED"
)

// Record is what the adapter keeps for one connector. It is the source of
// truth for the config a client sent and the state it asked for, and for
// nothing the engine reads.
type Record struct {
	// Version is the record format; see storeVersion.
	Version int `json:"version"`
	// Name is the connector name as the client sent it.
	Name string `json:"name"`
	// Config is the connector config exactly as received, without the name
	// Connect adds on the way out.
	Config map[string]string `json:"config"`
	// PipelineID is the pipeline the connector was translated into.
	PipelineID string `json:"pipelineId"`
	// Type is TypeSource or TypeSink.
	Type string `json:"type"`
	// Topics are the topics the translated pipeline reads or writes.
	Topics []string `json:"topics,omitempty"`
	// RequestedState is the state the client last asked for.
	RequestedState string `json:"requestedState"`
	// Generation counts config changes. The pipeline carries the generation it
	// was built from, so a crash between the two writes is repaired at start.
	Generation int64 `json:"generation"`
	// Report is the compatibility report of the translation (report.json of
	// migrate), served at /conduit/connectors/{name}/report. It holds no
	// secret values: migrate redacts them.
	Report json.RawMessage `json:"report,omitempty"`
	// AcceptedGapCodes are the codes of the gaps the request that wrote this
	// config accepted by name (Conduit-Accept-Gap-Codes), sorted. The config
	// translates only with them, so a translation of it at startup, a PUT of
	// the same config and a revive apply them again; a changed config applies
	// only what its own request names. Absent in a record written before the
	// header existed, which accepted nothing. Additive: a version that does not
	// read it re-translates without it and, finding the config blocked, leaves
	// the pipeline as it is (see Reconcile).
	AcceptedGapCodes []string `json:"acceptedGapCodes,omitempty"`
	// AcceptedGaps identifies the findings those codes accepted, so a carry-over
	// accepts only findings the caller saw: a rule upgrade can add a finding
	// that shares an accepted code, and that one was never acknowledged. Nil in a
	// record written before findings were recorded (codes only), which is
	// re-accepted, never trusted.
	AcceptedGaps *AcceptedGapSet `json:"acceptedGaps,omitempty"`
	// CreatedAt is when the connector was created.
	CreatedAt time.Time `json:"createdAt"`
	// DeletedAt is set by a soft delete; a deleted connector is hidden from
	// every read, and its pipeline and position are kept.
	DeletedAt *time.Time `json:"deletedAt,omitempty"`
	// DeleteRefusedAt is set when the last request for the connector was a
	// DELETE that was refused because it would discard offsets. It is cleared
	// by the next request that changes the connector.
	DeleteRefusedAt *time.Time `json:"deleteRefusedAt,omitempty"`
}

// acceptedGapSetVersion is the version of AcceptedGapSet's format.
const acceptedGapSetVersion = 1

// AcceptedGapSet is the identity of the findings a request accepted: for each,
// a fingerprint of its code, config path and reason (see gapFingerprint),
// sorted. A record whose set has another Version is read as holding only codes.
type AcceptedGapSet struct {
	Version  int      `json:"version"`
	Findings []string `json:"findings"`
}

// Store keeps connector records in the Conduit database under kcrest/v1/.
type Store struct {
	db database.DB
}

// NewStore returns a Store over db.
func NewStore(db database.DB) *Store { return &Store{db: db} }

func recordKey(name string) string { return keyPrefix + url.PathEscape(name) }

// Get returns the record of name, or [ErrNotFound]. A record written by a
// newer version is refused with kc.rest.store_version_unsupported.
func (s *Store) Get(ctx context.Context, name string) (*Record, error) {
	b, err := s.db.Get(ctx, recordKey(name))
	if err != nil {
		if cerrors.Is(err, database.ErrKeyNotExist) {
			return nil, ErrNotFound
		}
		return nil, storeUnavailable(err)
	}
	return decodeRecord(name, b)
}

// Put writes the record of r.Name. The record write is the last step of a
// create, so a failure leaves no partial state.
func (s *Store) Put(ctx context.Context, r *Record) error {
	r.Version = storeVersion
	b, err := json.Marshal(r)
	if err != nil {
		return cerrors.Errorf("kcrest: encode record: %w", err)
	}
	if err := s.db.Set(ctx, recordKey(r.Name), b); err != nil {
		return storeUnavailable(err)
	}
	return nil
}

// Delete removes the record of name. Deleting a record that does not exist is
// not an error.
func (s *Store) Delete(ctx context.Context, name string) error {
	if err := s.db.Set(ctx, recordKey(name), nil); err != nil {
		return storeUnavailable(err)
	}
	return nil
}

// List returns every record, sorted by name. A record that cannot be read
// (a newer version) is skipped here and refused when it is asked for by name;
// it is never served half-understood.
func (s *Store) List(ctx context.Context) ([]*Record, error) {
	keys, err := s.db.GetKeys(ctx, keyPrefix)
	if err != nil {
		return nil, storeUnavailable(err)
	}
	out := make([]*Record, 0, len(keys))
	for _, k := range keys {
		name, err := url.PathUnescape(strings.TrimPrefix(k, keyPrefix))
		if err != nil {
			continue
		}
		r, err := s.Get(ctx, name)
		switch {
		case err == nil:
			out = append(out, r)
		case cerrors.Is(err, ErrNotFound):
		default:
			if ce, ok := conduiterr.Get(err); ok && ce.Code == CodeStoreVersionUnsupported {
				continue
			}
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func decodeRecord(name string, b []byte) (*Record, error) {
	var r Record
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, storeUnavailable(cerrors.Errorf("decode record of %q: %w", name, err))
	}
	if r.Version > storeVersion {
		return nil, codedError(CodeStoreVersionUnsupported,
			"the record of connector "+name+" was written by a newer Conduit than this one",
			"", "upgrade Conduit to the version that wrote it, or remove the connector with that version")
	}
	return &r, nil
}

// storeUnavailable is the error of a failed database call. The message is
// fixed: the cause (a driver or file system error that can name hosts, paths
// or SQL) stays in the error chain for the server log and never reaches a
// client.
func storeUnavailable(err error) error {
	return conduiterr.Wrap(CodeStoreUnavailable, "the Conduit database is unavailable", err)
}
