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

package provisioning

import (
	"context"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/provisioning/config"
)

// alignLegacyIDs maps the ids of desired onto the ids a v0.17 to v0.22
// `conduit pipelines deploy` stored for the same resources, and returns the
// result. Those clients sent already-enriched ids that the server enriched a
// second time, so a connector written as `src` in pipeline `p` was stored as
// `p:p:src` (and its processors as `p:p:src:p:src:<id>`, pipeline-level
// processors as `p:p:<id>`), while a current client sends `src` and the server
// enriches it to `p:src`. Without this mapping the planner sees an unchanged
// file as "delete p:p:src, create p:src": the stored source position is
// dropped (invariants 2 and 3).
//
// The stored id is kept as it is; nothing is renamed, because an id cannot be
// renamed together with its position atomically. Only the exact shape is
// matched: desired id D, stored id `<pipeline>:D`, D not stored itself, and
// `<pipeline>:D` not claimed by another desired id; for a connector also the
// same type and plugin. Anything else is left alone and so still plans a
// delete and create, which is refused when it drops a position.
//
// Known ambiguity: a connector whose id in the file is literally `<pipeline>:x`
// is stored as `<pipeline>:<pipeline>:x`, the same as a legacy `x`. If that
// file later changes the id to `x`, the connector is updated in place instead
// of replaced. That keeps its position (the same as any in-place settings
// change on an unchanged id) and never drops one.
func alignLegacyIDs(old, desired config.Pipeline) config.Pipeline {
	if desired.ID == "" || (len(old.Connectors) == 0 && len(old.Processors) == 0) {
		return desired
	}
	prefix := desired.ID + ":"

	// Copy before writing: desired belongs to the caller.
	out := desired
	out.Connectors = append([]config.Connector(nil), desired.Connectors...)
	out.Processors = append([]config.Processor(nil), desired.Processors...)

	desiredConn := make(map[string]bool, len(desired.Connectors))
	for _, c := range desired.Connectors {
		desiredConn[c.ID] = true
	}
	oldConn := make(map[string]config.Connector, len(old.Connectors))
	for _, c := range old.Connectors {
		oldConn[c.ID] = c
	}
	for i, c := range out.Connectors {
		legacy := prefix + c.ID
		oc, stored := oldConn[legacy]
		_, direct := oldConn[c.ID]
		// guard: legacy-id-alias tests=TestPlan_LegacyDoubledIDs|TestAlignLegacyIDs|TestUpgradedDeploy
		if c.ID != "" && !direct && stored && !desiredConn[legacy] && oc.Type == c.Type && oc.Plugin == c.Plugin {
			out.Connectors[i].ID = legacy
			out.Connectors[i].Processors = alignProcessorIDs(oc.Processors, c.Processors, legacy+":")
		}
	}
	out.Processors = alignProcessorIDs(old.Processors, out.Processors, prefix)
	return out
}

// alignProcessorIDs maps processor ids of desired to stored ones of the form
// parentPrefix+id, under the same exact-match rules as alignLegacyIDs.
func alignProcessorIDs(old, desired []config.Processor, parentPrefix string) []config.Processor {
	if len(desired) == 0 {
		return desired
	}
	oldIDs := make(map[string]config.Processor, len(old))
	for _, p := range old {
		oldIDs[p.ID] = p
	}
	desiredIDs := make(map[string]bool, len(desired))
	for _, p := range desired {
		desiredIDs[p.ID] = true
	}
	out := append([]config.Processor(nil), desired...)
	for i, p := range out {
		legacy := parentPrefix + p.ID
		op, stored := oldIDs[legacy]
		_, direct := oldIDs[p.ID]
		if p.ID != "" && !direct && stored && !desiredIDs[legacy] && op.Plugin == p.Plugin {
			out[i].ID = legacy
		}
	}
	return out
}

// alignedToStored exports the stored pipeline and aligns desired to it. An
// export error leaves desired as it is: the caller's own export reports it.
func (s *Service) alignedToStored(ctx context.Context, desired config.Pipeline) config.Pipeline {
	old, err := s.Export(ctx, desired.ID)
	if err != nil && !cerrors.Is(err, pipeline.ErrInstanceNotFound) {
		return desired
	}
	return alignLegacyIDs(old, desired)
}

// aliasedIDs lists "desired -> stored" for every id alignLegacyIDs changed, for
// the log line that makes the mapping auditable. It is nil when none changed.
func aliasedIDs(before, after config.Pipeline) []string {
	var out []string
	add := func(a, b string) {
		if a != b {
			out = append(out, a+" -> "+b)
		}
	}
	for i, c := range before.Connectors {
		add(c.ID, after.Connectors[i].ID)
		for j, p := range c.Processors {
			add(p.ID, after.Connectors[i].Processors[j].ID)
		}
	}
	for i, p := range before.Processors {
		add(p.ID, after.Processors[i].ID)
	}
	return out
}
