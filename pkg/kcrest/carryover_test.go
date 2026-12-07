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
	"net/http"
	"testing"

	"github.com/matryer/is"
)

// The acceptance stored with a connector is carried over to a request that
// names no codes (Strimzi and Terraform resend the config on every reconcile).
// It covers the findings the caller saw, not every finding that shares an
// accepted code: a rule upgrade can add one, and the caller never
// acknowledged it (invariants 3 and 6).

const carryCodes = "kc.default_differs,kc.delivery_semantics_differ"

func carryHarness(t *testing.T, mk harnessMaker) (*harness, map[string]string) {
	t.Helper()
	h := mk(t, rulesBuiltin(t))
	cfg := jdbcSinkConfig("upsert", "record_key")
	if w := h.postAccepting("s", cfg, carryCodes); w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	return h, cfg
}

// An identical re-send is accepted, and the stored record names the findings.
func TestCarryOver_IdenticalResendIsAccepted(t *testing.T) {
	bothPaths(t, func(t *testing.T, mk harnessMaker) {
		is := is.New(t)
		h, cfg := carryHarness(t, mk)
		rec, err := NewStore(h.db).Get(context.Background(), "s")
		is.NoErr(err)
		is.True(rec.AcceptedGaps != nil)
		is.Equal(rec.AcceptedGaps.Version, acceptedGapSetVersion)
		is.True(len(rec.AcceptedGaps.Findings) >= 2) // each finding, not just its code

		w := h.putAccepting("s", cfg, "")
		is.Equal(w.Code, http.StatusOK)
		rec2, _ := NewStore(h.db).Get(context.Background(), "s")
		is.Equal(rec2.Generation, rec.Generation) // a no-op
	})
}

// A rule upgrade that adds a finding sharing an accepted code is refused, the
// finding is listed, and nothing changes. The upgrade is simulated by removing
// one finding's fingerprint from the stored set: the translation then holds a
// finding of an accepted code that the stored acceptance does not cover.
func TestCarryOver_NewSameCodeFindingIsRefused(t *testing.T) {
	bothPaths(t, func(t *testing.T, mk harnessMaker) {
		is := is.New(t)
		h, cfg := carryHarness(t, mk)
		ctx := context.Background()
		rec, _ := NewStore(h.db).Get(ctx, "s")
		dropped := rec.AcceptedGaps.Findings[0]
		rec.AcceptedGaps.Findings = rec.AcceptedGaps.Findings[1:]
		is.NoErr(NewStore(h.db).Put(ctx, rec))
		calls := len(h.eng.Calls())

		w := h.putAccepting("s", cfg, "")
		is.Equal(w.Code, http.StatusBadRequest)
		b := decode[gapBody](t, w)
		is.Equal(b.ConduitCode, "kc.rest.gap_reacceptance_required")
		is.Equal(len(b.Report), 1) // exactly the finding the stored acceptance lacks
		is.True(b.Report[0].AcceptHeader != "")
		is.True(b.Report[0].Reason != "")
		is.Equal(len(h.eng.Calls()), calls) // nothing was applied
		rec2, _ := NewStore(h.db).Get(ctx, "s")
		is.Equal(rec2.Generation, rec.Generation)
		_ = dropped

		// Named again, it is accepted and the record covers it.
		w = h.putAccepting("s", cfg, carryCodes)
		is.Equal(w.Code, http.StatusOK)
		rec3, _ := NewStore(h.db).Get(ctx, "s")
		is.Equal(len(rec3.AcceptedGaps.Findings), len(rec.AcceptedGaps.Findings)+1)
		is.Equal(h.putAccepting("s", cfg, "").Code, http.StatusOK)
	})
}

// A record that holds only codes (written before findings were recorded) is
// never trusted: the caller is told to resend the header.
func TestCarryOver_OldStoredFormatNeedsReacceptance(t *testing.T) {
	bothPaths(t, func(t *testing.T, mk harnessMaker) {
		is := is.New(t)
		h, cfg := carryHarness(t, mk)
		ctx := context.Background()
		calls := len(h.eng.Calls())
		for name, set := range map[string]*AcceptedGapSet{
			"codes only":    nil,
			"other version": {Version: acceptedGapSetVersion + 1, Findings: []string{"x"}},
		} {
			rec, _ := NewStore(h.db).Get(ctx, "s")
			rec.AcceptedGaps = set
			is.NoErr(NewStore(h.db).Put(ctx, rec))
			w := h.putAccepting("s", cfg, "")
			is.Equal(w.Code, http.StatusBadRequest)
			b := decode[gapBody](t, w)
			is.Equal(b.ConduitCode, "kc.rest.gap_reacceptance_required")
			is.True(len(b.Report) >= 2)         // every finding is listed
			is.Equal(len(h.eng.Calls()), calls) // nothing was applied
			t.Log(name, "refused")
		}
		// Resending the header re-accepts, and the record is upgraded.
		w := h.putAccepting("s", cfg, carryCodes)
		is.Equal(w.Code, http.StatusOK)
		rec, _ := NewStore(h.db).Get(ctx, "s")
		is.True(rec.AcceptedGaps != nil && rec.AcceptedGaps.Version == acceptedGapSetVersion)
		is.Equal(h.putAccepting("s", cfg, "").Code, http.StatusOK)
	})
}

// A record that accepted nothing carries over nothing and needs no
// re-acceptance: its config has no gap.
func TestCarryOver_NothingAcceptedNeedsNothing(t *testing.T) {
	bothPaths(t, func(t *testing.T, mk harnessMaker) {
		is := is.New(t)
		h := mk(t, nil)
		cfg := okConfig()
		is.Equal(h.post("probe", cfg).Code, http.StatusCreated)
		is.Equal(h.putAccepting("probe", cfg, "").Code, http.StatusOK)
	})
}
