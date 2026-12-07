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

// Package startcheck holds the checks both lifecycle engines run when a
// pipeline starts, before anything is built or opened. They read the stored
// pipeline entity (its connectors, processors and DLQ settings) and the plugin
// registries' cached specifications; they dispense no plugin and start no
// process, so a refused start reads nothing from a source and acks nothing
// (invariants 1 and 3).
//
// Today the checks are the placement rules of the Debezium-compatible output
// (docs/design-documents/20261012-debezium-compatible-output.md, "Where the
// rules run"). They are keyed on debezium.encode being in the pipeline, or on a
// source running in Debezium mode: a pipeline with neither is not examined
// beyond locating the processors, so the package adds no behavior to pipelines
// that do not use the mode.
//
// # The rules
//
//   - debezium.encode_not_last: nothing runs after the encoder on the path to a
//     destination, including processors attached to a destination connector.
//   - debezium.encode_condition_unsupported: the encoder has no condition.
//   - debezium.encode_destination_unsupported: every destination the encoder
//     feeds declares the conduit.capability.messages.version parameter with a
//     declared default of at least the plan frame version. Only the
//     specification's declared default is read, never the connector's
//     configuration.
//   - debezium.capability_reserved: no connector or DLQ setting uses the
//     reserved conduit.capability.* prefix.
//   - debezium.dlq_not_halting: the DLQ halts on the first failed record.
//   - debezium.encode_missing: every path from a source with debezium.enabled
//     to each destination has an encoder (on the source, at pipeline level or
//     on that destination).
//   - debezium.standalone_before_encode: no standalone processor or source
//     connector sits before the encoder (issue #3124).
//
// Every rule that cannot be evaluated because a specification or a plugin kind
// cannot be resolved fails closed with the rule's code.
//
// # Invariants
//
// Check reads only; it changes nothing and acks nothing. A check that cannot
// decide refuses (invariant: fail closed at decision points).
//
// # Neighbours
//
// pkg/lifecycle and pkg/lifecycle-poc call [Check] from startRun before
// buildRunnablePipeline. The Kafka destination
// (conduit-connector-kafka) declares the capability parameter the plan rule
// reads.
package startcheck

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/plugin"
	"github.com/conduitio/conduit/pkg/processor"
)

const (
	// encodePlugin is the plugin name of the encoder.
	encodePlugin = "debezium.encode"
	// debeziumEnabledSetting is the Postgres source's switch for the mode.
	debeziumEnabledSetting = "debezium.enabled"
	// capabilityPrefix is reserved for capability markers declared by plugin
	// specifications.
	capabilityPrefix = "conduit.capability."
	// capabilityMessagesParam is the capability a destination declares to say
	// it reads message plans.
	capabilityMessagesParam = capabilityPrefix + "messages.version"
	// planFrameVersion is the plan frame version the encoder writes. A
	// destination must declare at least this.
	planFrameVersion = 1
)

// ConnectorGetter fetches a stored connector instance.
type ConnectorGetter interface {
	Get(ctx context.Context, id string) (*connector.Instance, error)
}

// ProcessorGetter fetches a stored processor instance.
type ProcessorGetter interface {
	Get(ctx context.Context, id string) (*processor.Instance, error)
}

// Env is what the checks read besides the pipeline itself.
type Env struct {
	Connectors ConnectorGetter
	Processors ProcessorGetter
	// ConnectorPlugin resolves a connector plugin name to its specification and
	// kind from the registries' cached lists. Nil means "cannot say", which
	// makes the rules that need it refuse.
	ConnectorPlugin func(name string) (spec pconnector.Specification, standalone, ok bool)
	// ProcessorStandalone reports whether a processor plugin name resolves to a
	// standalone plugin, and whether it resolved. Nil means "cannot say".
	ProcessorStandalone func(name string) (standalone, ok bool)
}

// Where an encoder sits.
const (
	scopeSource      = "source"
	scopePipeline    = "pipeline"
	scopeDestination = "destination"
)

// stage is one processor on the path, with where it sits.
type stage struct {
	inst *processor.Instance
	// path is a JSON pointer-like location for the Suggestion.
	where string
}

// topology is the pipeline's connectors and processors in data-flow order.
type topology struct {
	sources []*connector.Instance
	dests   []*connector.Instance
	// srcProcs[i] are the processors attached to sources[i], in order.
	srcProcs [][]stage
	// pipeProcs are the pipeline-level processors, in order.
	pipeProcs []stage
	// destProcs[i] are the processors attached to dests[i], in order.
	destProcs [][]stage
}

// Check runs the placement rules for pl. It returns nil for a pipeline that
// does not use the Debezium-compatible output, and the first refusal otherwise,
// in a fixed rule order so the error is deterministic.
func Check(ctx context.Context, pl *pipeline.Instance, env Env) error {
	t, err := load(ctx, pl, env)
	if err != nil {
		return err
	}

	encoders, err := t.encoders(env)
	if err != nil {
		return err
	}
	// A debezium.enabled that is not a boolean is refused whether or not the
	// pipeline has an encoder: a typo must not read as "off".
	enabled, err := debeziumEnabledSources(pl, t)
	if err != nil {
		return err
	}
	if len(encoders) == 0 {
		return checkMissing(pl, t, enabled)
	}

	for _, rule := range []func(*pipeline.Instance, *topology, Env, []located) error{
		checkStandaloneBefore,
		checkNotLast,
		checkCondition,
		checkDestinations,
		checkReserved,
		checkDLQ,
	} {
		if err := rule(pl, t, env, encoders); err != nil {
			return err
		}
	}
	return checkCovered(pl, t, enabled, encoders)
}

func load(ctx context.Context, pl *pipeline.Instance, env Env) (*topology, error) {
	t := &topology{}
	procs := func(ids []string, base string) ([]stage, error) {
		out := make([]stage, 0, len(ids))
		for i, id := range ids {
			p, err := env.Processors.Get(ctx, id)
			if err != nil {
				return nil, cerrors.Errorf("could not fetch processor %q: %w", id, err)
			}
			out = append(out, stage{inst: p, where: fmt.Sprintf("%s/%d (processor %q)", base, i, id)})
		}
		return out, nil
	}

	var err error
	if t.pipeProcs, err = procs(pl.ProcessorIDs, "/processors"); err != nil {
		return nil, err
	}
	for i, id := range pl.ConnectorIDs {
		c, err := env.Connectors.Get(ctx, id)
		if err != nil {
			return nil, cerrors.Errorf("could not fetch connector %q: %w", id, err)
		}
		c.RLock()
		ids := append([]string(nil), c.ProcessorIDs...)
		typ := c.Type
		c.RUnlock()
		ps, err := procs(ids, fmt.Sprintf("/connectors/%d/processors", i))
		if err != nil {
			return nil, err
		}
		if typ == connector.TypeSource {
			t.sources = append(t.sources, c)
			t.srcProcs = append(t.srcProcs, ps)
		} else {
			t.dests = append(t.dests, c)
			t.destProcs = append(t.destProcs, ps)
		}
	}
	return t, nil
}

// located is an encoder and where it sits.
type located struct {
	stage
	// scope is where the encoder sits; idx is the connector's
	// position in t.sources or t.dests for the latter two; pos is the encoder's
	// position in its processor list.
	scope string
	idx   int
	pos   int
}

// isEncoder reports whether p is the built-in debezium.encode. The name alone
// is not trusted: with an unprefixed name a standalone processor of the same
// name shadows the built-in one at run time (standalone plugins take
// precedence), so a name match is resolved through the registry like
// processorKind does, and anything that is not a built-in result is refused:
// a standalone plugin with the encoder's name, or a name that cannot be
// resolved, fails closed with debezium.encode_not_builtin.
func isEncoder(env Env, where string, p *processor.Instance) (bool, error) {
	fn := plugin.FullName(p.Plugin)
	if fn.PluginName() != encodePlugin {
		return false, nil
	}
	standalone, ok := processorKind(env, p.Plugin)
	// Invariant 3: a name match is not trusted; only a built-in resolution is
	// the encoder, anything else is refused.
	// guard: startcheck-encoder-must-resolve-builtin tests=^TestCheck_EncoderIsResolvedNotTrustedByName$
	if !ok || standalone {
		why := "resolves to a standalone plugin, which would run instead of the built-in encoder"
		if !ok {
			why = "cannot be resolved to the built-in encoder"
		}
		return false, refuse(CodeEncodeNotBuiltin, where,
			fmt.Sprintf("processor %q (%s) is named like the built-in %s but %s", p.ID, p.Plugin, encodePlugin, why),
			"use builtin:debezium.encode, and rename or remove any standalone processor called debezium.encode")
	}
	return true, nil
}

func (t *topology) encoders(env Env) ([]located, error) {
	var out []located
	add := func(s stage, scope string, idx, pos int) error {
		is, err := isEncoder(env, s.where, s.inst)
		if err != nil {
			return err
		}
		if is {
			out = append(out, located{stage: s, scope: scope, idx: idx, pos: pos})
		}
		return nil
	}
	for i, ps := range t.srcProcs {
		for j, s := range ps {
			if err := add(s, scopeSource, i, j); err != nil {
				return nil, err
			}
		}
	}
	for j, s := range t.pipeProcs {
		if err := add(s, scopePipeline, 0, j); err != nil {
			return nil, err
		}
	}
	for i, ps := range t.destProcs {
		for j, s := range ps {
			if err := add(s, scopeDestination, i, j); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func refuse(code conduiterr.Code, path, msg, suggestion string) error {
	e := conduiterr.New(code, msg)
	e.ConfigPath = path
	e.Suggestion = suggestion
	return e
}

// debeziumEnabledSources returns, per source, whether debezium.enabled is on,
// and refuses a value that is not a boolean (debezium.enabled_invalid). A
// non-literal value (an environment reference) cannot be evaluated here and is
// treated as enabled, which fails closed: it then needs an encoder.
func debeziumEnabledSources(pl *pipeline.Instance, t *topology) (map[int]bool, error) {
	on := map[int]bool{}
	for i, src := range t.sources {
		src.RLock()
		raw, set := src.Config.Settings[debeziumEnabledSetting]
		id := src.ID
		src.RUnlock()
		if !set {
			continue
		}
		raw = strings.TrimSpace(raw)
		if strings.Contains(raw, "${") {
			on[i] = true
			continue
		}
		v, err := strconv.ParseBool(raw)
		// Invariant 3: a value that is not a boolean is refused, never read as
		// "off" (ParseBool returns false with the error).
		// guard: startcheck-enabled-must-be-boolean tests=^TestCheck_DebeziumEnabledMustBeABoolean$
		if err != nil {
			return nil, refuse(CodeEnabledInvalid,
				fmt.Sprintf("/connectors/%d/settings/%s", i, debeziumEnabledSetting),
				fmt.Sprintf("pipeline %s: source connector %q has %s set to a value that is not a boolean (%d bytes)", pl.ID, id, debeziumEnabledSetting, len(raw)),
				"set debezium.enabled to true or false")
		}
		on[i] = v
	}
	return on, nil
}

// checkMissing is the one rule keyed on the source: a source in Debezium mode
// needs an encoder.
func checkMissing(pl *pipeline.Instance, t *topology, enabled map[int]bool) error {
	for i, src := range t.sources {
		if !enabled[i] {
			continue
		}
		src.RLock()
		id := src.ID
		src.RUnlock()
		return refuse(CodeEncodeMissing,
			fmt.Sprintf("/connectors/%d/settings/%s", i, debeziumEnabledSetting),
			fmt.Sprintf("pipeline %s: source connector %q runs in Debezium mode but the pipeline has no %s processor, so typed records would reach the destination unencoded", pl.ID, id, encodePlugin),
			"add the debezium.encode processor as the last processor on the destination connector, or set debezium.enabled to false")
	}
	return nil
}

// checkCovered requires a debezium.encode on every path from each source in
// Debezium mode to each destination. An encoder somewhere in the pipeline is
// not enough: one on the Kafka destination leaves a second destination
// receiving typed records, and one on a single source leaves the other
// Debezium source unencoded. A path is covered by an encoder on the source, at
// pipeline level, or on the destination itself.
func checkCovered(pl *pipeline.Instance, t *topology, enabled map[int]bool, encs []located) error {
	pipelineWide := false
	bySource := map[int]bool{}
	byDest := map[int]bool{}
	for _, e := range encs {
		switch e.scope {
		case scopePipeline:
			pipelineWide = true
		case scopeSource:
			bySource[e.idx] = true
		default:
			byDest[e.idx] = true
		}
	}
	for i, src := range t.sources {
		if !enabled[i] {
			continue
		}
		for j, dest := range t.dests {
			// Invariant 6: typed records with debezium.* metadata never reach a
			// destination unencoded; an uncovered path refuses the start.
			// guard: startcheck-every-path-encoded tests=^(TestCheck_EncodeMissingOnSomePath|TestStart_RefusesDebeziumSourceWithAnUnencodedPath)$
			if !pipelineWide && !bySource[i] && !byDest[j] {
				src.RLock()
				sid := src.ID
				src.RUnlock()
				dest.RLock()
				did := dest.ID
				dest.RUnlock()
				return refuse(CodeEncodeMissing,
					fmt.Sprintf("/connectors/%d/settings/%s", i, debeziumEnabledSetting),
					fmt.Sprintf("pipeline %s: source connector %q runs in Debezium mode but no %s processor sits on its path to destination connector %q, so typed records would reach it unencoded", pl.ID, sid, encodePlugin, did),
					"add the debezium.encode processor as the last processor on every destination connector the source feeds (or on the source, or at pipeline level), or set debezium.enabled to false")
			}
		}
	}
	return nil
}

// before returns the processors that run before the encoder e on the path
// from a source: the processors of every source (a pipeline-level encoder sees
// records from all of them), the pipeline-level ones ahead of it, and for a
// destination-level encoder the pipeline-level ones and the destination's own
// ahead of it.
func (t *topology) before(e located) []stage {
	var out []stage
	switch e.scope {
	case scopeSource:
		out = append(out, t.srcProcs[e.idx][:e.pos]...)
	case scopePipeline:
		for _, ps := range t.srcProcs {
			out = append(out, ps...)
		}
		out = append(out, t.pipeProcs[:e.pos]...)
	default: // destination
		for _, ps := range t.srcProcs {
			out = append(out, ps...)
		}
		out = append(out, t.pipeProcs...)
		out = append(out, t.destProcs[e.idx][:e.pos]...)
	}
	return out
}

// after returns the processors that run after the encoder e on the path to a
// destination.
func (t *topology) after(e located) []stage {
	var out []stage
	switch e.scope {
	case scopeSource:
		out = append(out, t.srcProcs[e.idx][e.pos+1:]...)
		out = append(out, t.pipeProcs...)
		for _, ps := range t.destProcs {
			out = append(out, ps...)
		}
	case scopePipeline:
		out = append(out, t.pipeProcs[e.pos+1:]...)
		for _, ps := range t.destProcs {
			out = append(out, ps...)
		}
	default:
		out = append(out, t.destProcs[e.idx][e.pos+1:]...)
	}
	return out
}

// affected returns the destinations an encoder feeds.
func (t *topology) affected(e located) []int {
	if e.scope == scopeDestination {
		return []int{e.idx}
	}
	idx := make([]int, len(t.dests))
	for i := range idx {
		idx[i] = i
	}
	return idx
}

func checkNotLast(pl *pipeline.Instance, t *topology, _ Env, encs []located) error {
	for _, e := range encs {
		if later := t.after(e); len(later) > 0 {
			return refuse(CodeEncodeNotLast, e.where,
				fmt.Sprintf("pipeline %s: processor %q runs after %s, and would see converter bytes instead of a record", pl.ID, later[0].inst.ID, encodePlugin),
				"make debezium.encode the last processor on the destination connector, and move the other processors before it")
		}
	}
	return nil
}

func checkCondition(pl *pipeline.Instance, _ *topology, _ Env, encs []located) error {
	for _, e := range encs {
		if strings.TrimSpace(e.inst.Condition) != "" {
			return refuse(CodeEncodeConditionUnsupported, e.where+"/condition",
				fmt.Sprintf("pipeline %s: %s has a condition, so a record that skips it would reach the destination as an ordinary message", pl.ID, encodePlugin),
				"remove the condition from debezium.encode and filter earlier in the pipeline instead")
		}
	}
	return nil
}

func checkDestinations(pl *pipeline.Instance, t *topology, env Env, encs []located) error {
	for _, e := range encs {
		for _, i := range t.affected(e) {
			dest := t.dests[i]
			dest.RLock()
			plug, id := dest.Plugin, dest.ID
			dest.RUnlock()
			if capable, why := planCapable(env, plug); !capable {
				return refuse(CodeEncodeDestinationUnsupported,
					fmt.Sprintf("/connectors/%s", id),
					fmt.Sprintf("pipeline %s: destination connector %q (%s) %s, so it would write the message plan as a record", pl.ID, id, plug, why),
					"use a destination that declares "+capabilityMessagesParam+" (the Kafka destination does), or run debezium.encode on that destination only")
			}
		}
	}
	return nil
}

// planCapable reports whether the destination plugin declares that it reads
// message plans. Only the specification's declared default is read: the
// parameter carries an inclusion validation whose single value equals the
// default, so a user cannot set it to claim a capability.
func planCapable(env Env, pluginName string) (bool, string) {
	if env.ConnectorPlugin == nil {
		return false, "cannot be checked for message-plan support (no plugin registry)"
	}
	spec, _, ok := env.ConnectorPlugin(pluginName)
	if !ok {
		return false, "cannot be checked for message-plan support (the plugin is not in the registry)"
	}
	p, declared := spec.DestinationParams[capabilityMessagesParam]
	if !declared {
		return false, "does not declare " + capabilityMessagesParam
	}
	v, err := strconv.Atoi(strings.TrimSpace(p.Default))
	if err != nil || v < planFrameVersion {
		return false, fmt.Sprintf("declares %s below the plan frame version %d", capabilityMessagesParam, planFrameVersion)
	}
	return true, ""
}

func checkReserved(pl *pipeline.Instance, t *topology, _ Env, _ []located) error {
	scan := func(path string, settings map[string]string) error {
		for k := range settings {
			if strings.HasPrefix(strings.TrimSpace(k), capabilityPrefix) {
				return refuse(CodeCapabilityReserved, path+"/"+k,
					fmt.Sprintf("pipeline %s: the setting %q uses the reserved %s prefix, which only a plugin specification may declare", pl.ID, k, capabilityPrefix),
					"remove the setting; capabilities come from the plugin, not from configuration")
			}
		}
		return nil
	}
	for _, c := range append(append([]*connector.Instance(nil), t.sources...), t.dests...) {
		c.RLock()
		settings, id := c.Config.Settings, c.ID
		c.RUnlock()
		if err := scan(fmt.Sprintf("/connectors/%s/settings", id), settings); err != nil {
			return err
		}
	}
	return scan("/dead-letter-queue/settings", pl.DLQ.Settings)
}

func checkDLQ(pl *pipeline.Instance, _ *topology, _ Env, _ []located) error {
	if pl.DLQ.WindowSize == 1 && pl.DLQ.WindowNackThreshold == 0 {
		return nil
	}
	return refuse(CodeDLQNotHalting, "/dead-letter-queue",
		fmt.Sprintf("pipeline %s: the dead-letter queue window is size %d with nack threshold %d; a pipeline with %s must halt on the first failed record, because dead-lettering one event of a key breaks per-key order for consumers (a window size of 0 disables the window, and the pipeline never stops)",
			pl.ID, pl.DLQ.WindowSize, pl.DLQ.WindowNackThreshold, encodePlugin),
		"set dead-letter-queue window-size to 1 and window-nack-threshold to 0")
}

func checkStandaloneBefore(pl *pipeline.Instance, t *topology, env Env, encs []located) error {
	for _, e := range encs {
		for _, s := range t.before(e) {
			standalone, ok := processorKind(env, s.inst.Plugin)
			if !ok {
				return refuse(CodeStandaloneBeforeEncode, s.where,
					fmt.Sprintf("pipeline %s: processor %q (%s) runs before %s and cannot be checked for crossing the plugin protocol", pl.ID, s.inst.ID, s.inst.Plugin, encodePlugin),
					"use a built-in processor before debezium.encode, or move this processor after it")
			}
			if standalone {
				return refuse(CodeStandaloneBeforeEncode, s.where,
					fmt.Sprintf("pipeline %s: standalone processor %q runs before %s; records cross the plugin protocol there, which turns integers above 2^53 into floats and bytes into base64", pl.ID, s.inst.ID, encodePlugin),
					"use built-in processors before debezium.encode, or move this processor after it")
			}
		}
		// A standalone source connector hands its records over the same
		// protocol. Only sources whose records reach this encoder count.
		srcs := t.sources
		if e.scope == scopeSource {
			srcs = t.sources[e.idx : e.idx+1]
		}
		for _, src := range srcs {
			src.RLock()
			plug, id := src.Plugin, src.ID
			src.RUnlock()
			standalone, ok := connectorKind(env, plug)
			if !ok || standalone {
				why := "is a standalone plugin"
				if !ok {
					why = "cannot be checked for crossing the plugin protocol"
				}
				return refuse(CodeStandaloneBeforeEncode, fmt.Sprintf("/connectors/%s", id),
					fmt.Sprintf("pipeline %s: source connector %q (%s) %s, so its records cross the plugin protocol before %s", pl.ID, id, plug, why, encodePlugin),
					"use the built-in Postgres source in Debezium mode with debezium.encode")
			}
		}
	}
	return nil
}

// processorKind reports whether a processor plugin is standalone. An explicit
// prefix is decided by the name alone; an unprefixed name needs the registry.
func processorKind(env Env, name string) (standalone, ok bool) {
	switch plugin.FullName(name).PluginType() {
	case plugin.PluginTypeBuiltin:
		return false, true
	case plugin.PluginTypeStandalone:
		return true, true
	}
	if env.ProcessorStandalone == nil {
		return false, false
	}
	return env.ProcessorStandalone(name)
}

func connectorKind(env Env, name string) (standalone, ok bool) {
	switch plugin.FullName(name).PluginType() {
	case plugin.PluginTypeBuiltin:
		return false, true
	case plugin.PluginTypeStandalone:
		return true, true
	}
	if env.ConnectorPlugin == nil {
		return false, false
	}
	_, standalone, ok = env.ConnectorPlugin(name)
	return standalone, ok
}
