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

package startcheck

import (
	"context"
	"fmt"
	"testing"

	commonsconfig "github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/processor"
	"github.com/matryer/is"
)

type fakeConns map[string]*connector.Instance

func (f fakeConns) Get(_ context.Context, id string) (*connector.Instance, error) {
	if c, ok := f[id]; ok {
		return c, nil
	}
	return nil, cerrors.New("no such connector")
}

type fakeProcs map[string]*processor.Instance

func (f fakeProcs) Get(_ context.Context, id string) (*processor.Instance, error) {
	if p, ok := f[id]; ok {
		return p, nil
	}
	return nil, cerrors.New("no such processor")
}

// world builds a pipeline and the Env that resolves it.
type world struct {
	pl    *pipeline.Instance
	conns fakeConns
	procs fakeProcs
	env   Env
}

func capableSpec() pconnector.Specification {
	return pconnector.Specification{DestinationParams: commonsconfig.Parameters{
		capabilityMessagesParam: {Default: "1"},
	}}
}

func newWorld() *world {
	w := &world{
		pl:    &pipeline.Instance{ID: "p1", DLQ: pipeline.DefaultDLQ},
		conns: fakeConns{},
		procs: fakeProcs{},
	}
	w.env = Env{
		Connectors: w.conns,
		Processors: w.procs,
		ConnectorPlugin: func(name string) (pconnector.Specification, bool, bool) {
			switch name {
			case "builtin:postgres":
				return pconnector.Specification{}, false, true
			case "builtin:kafka":
				return capableSpec(), false, true
			case "builtin:file":
				return pconnector.Specification{}, false, true
			case "builtin:kafka-old":
				return pconnector.Specification{DestinationParams: commonsconfig.Parameters{capabilityMessagesParam: {Default: "0"}}}, false, true
			case "standalone:pg":
				return pconnector.Specification{}, true, true
			case "pg-plain":
				return pconnector.Specification{}, true, true
			}
			return pconnector.Specification{}, false, false
		},
		ProcessorStandalone: func(name string) (bool, bool) {
			switch name {
			case "mask", "field.set", "debezium.encode":
				return false, true
			case "wasm-thing":
				return true, true
			}
			return false, false
		},
	}
	return w
}

func (w *world) source(id, plug string, settings map[string]string, procIDs ...string) {
	w.conns[id] = &connector.Instance{ID: id, Type: connector.TypeSource, Plugin: plug, Config: connector.Config{Settings: settings}, ProcessorIDs: procIDs}
	w.pl.ConnectorIDs = append(w.pl.ConnectorIDs, id)
}

func (w *world) dest(id, plug string, settings map[string]string, procIDs ...string) {
	w.conns[id] = &connector.Instance{ID: id, Type: connector.TypeDestination, Plugin: plug, Config: connector.Config{Settings: settings}, ProcessorIDs: procIDs}
	w.pl.ConnectorIDs = append(w.pl.ConnectorIDs, id)
}

func (w *world) proc(id, plug, condition string) {
	w.procs[id] = &processor.Instance{ID: id, Plugin: plug, Condition: condition}
}

func (w *world) pipelineProcs(ids ...string) { w.pl.ProcessorIDs = ids }

func (w *world) check() error { return Check(context.Background(), w.pl, w.env) }

func wantCode(t *testing.T, err error, code conduiterr.Code) {
	t.Helper()
	is := is.New(t)
	is.True(err != nil)
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code.Reason(), code.Reason())
	is.True(ce.Suggestion != "")
	is.True(ce.ConfigPath != "")
}

// good is the placement the design recommends: the built-in Postgres source in
// Debezium mode, built-in processors, debezium.encode last on the Kafka
// destination, the default halting DLQ.
func good() *world {
	w := newWorld()
	w.proc("mask", "builtin:field.set", "")
	w.proc("enc", "builtin:debezium.encode", "")
	w.source("src", "builtin:postgres", map[string]string{"debezium.enabled": "true"})
	w.dest("dst", "builtin:kafka", nil, "enc")
	w.pipelineProcs("mask")
	return w
}

func TestCheck_GoodPlacementStarts(t *testing.T) {
	is := is.New(t)
	is.NoErr(good().check())

	// the encoder at pipeline level, last, with a plan-capable destination
	w := newWorld()
	w.proc("enc", "debezium.encode", "") // an unprefixed name is the built-in
	w.source("src", "builtin:postgres", nil)
	w.dest("dst", "builtin:kafka", nil)
	w.pipelineProcs("enc")
	is.NoErr(w.check())
}

// A pipeline that does not use the mode is not examined: no rule applies, even
// ones its shape would break.
func TestCheck_PipelineWithoutDebeziumIsUntouched(t *testing.T) {
	is := is.New(t)
	w := newWorld()
	w.proc("a", "builtin:field.set", "")
	w.proc("b", "wasm-thing", "")
	w.source("src", "standalone:pg", nil)
	w.dest("dst", "builtin:file", nil, "a")
	w.pipelineProcs("b")
	w.pl.DLQ.WindowSize = 0 // would break debezium_dlq_not_halting if the mode were in use
	is.NoErr(w.check())

	// debezium.enabled false is not the mode either
	w = newWorld()
	w.source("src", "builtin:postgres", map[string]string{"debezium.enabled": "false"})
	w.dest("dst", "builtin:file", nil)
	is.NoErr(w.check())
}

// TestCheck_EncoderIsResolvedNotTrustedByName: a processor named like the
// encoder must resolve to the built-in one. With an unprefixed name a standalone
// plugin of the same name shadows the built-in at run time, so a name match
// alone would let it pass as the encoder.
func TestCheck_EncoderIsResolvedNotTrustedByName(t *testing.T) {
	place := func(plug string, mutate func(*world)) *world {
		w := good()
		w.proc("enc", plug, "")
		if mutate != nil {
			mutate(w)
		}
		return w
	}
	t.Run("an unprefixed name that resolves to a standalone plugin", func(t *testing.T) {
		w := place("debezium.encode", func(w *world) {
			w.env.ProcessorStandalone = func(name string) (bool, bool) { return name == "debezium.encode", true }
		})
		wantCode(t, w.check(), CodeEncodeNotBuiltin)
	})
	t.Run("an explicit standalone processor with the encoder's name", func(t *testing.T) {
		wantCode(t, place("standalone:debezium.encode", nil).check(), CodeEncodeNotBuiltin)
	})
	t.Run("an unprefixed name the registry cannot resolve fails closed", func(t *testing.T) {
		w := place("debezium.encode", func(w *world) {
			w.env.ProcessorStandalone = func(string) (bool, bool) { return false, false }
		})
		wantCode(t, w.check(), CodeEncodeNotBuiltin)
	})
	t.Run("no registry at all fails closed for an unprefixed name", func(t *testing.T) {
		w := place("debezium.encode", func(w *world) { w.env.ProcessorStandalone = nil })
		wantCode(t, w.check(), CodeEncodeNotBuiltin)
	})
	t.Run("an explicit builtin needs no registry", func(t *testing.T) {
		w := place("builtin:debezium.encode", func(w *world) { w.env.ProcessorStandalone = nil })
		is.New(t).NoErr(w.check())
	})
	t.Run("a standalone impostor is refused even in a pipeline with no debezium source", func(t *testing.T) {
		w := newWorld()
		w.proc("enc", "standalone:debezium.encode", "")
		w.source("src", "builtin:postgres", nil)
		w.dest("dst", "builtin:file", nil, "enc")
		wantCode(t, w.check(), CodeEncodeNotBuiltin)
	})
	t.Run("a versioned name resolves like the plain one", func(t *testing.T) {
		is.New(t).NoErr(place("builtin:debezium.encode@v0.1.0", nil).check())
	})
}

// TestCheck_DebeziumEnabledMustBeABoolean: a value ParseBool rejects (a typo,
// "yes", "on", an empty string) is refused with its own code, with or without an
// encoder, instead of reading as "off" and skipping the checks.
func TestCheck_DebeziumEnabledMustBeABoolean(t *testing.T) {
	for _, v := range []string{"yes", "on", "ture", "", "2", "enabled", "true false"} {
		t.Run("without an encoder/"+v, func(t *testing.T) {
			w := newWorld()
			w.source("src", "builtin:postgres", map[string]string{"debezium.enabled": v})
			w.dest("dst", "builtin:kafka", nil)
			wantCode(t, w.check(), CodeEnabledInvalid)
		})
		t.Run("with an encoder/"+v, func(t *testing.T) {
			w := good()
			w.conns["src"].Config.Settings["debezium.enabled"] = v
			wantCode(t, w.check(), CodeEnabledInvalid)
		})
	}
	// every literal ParseBool accepts is a decision: false does not need an encoder
	for _, v := range []string{"false", "FALSE", "0", "f", "F", " false "} {
		t.Run("off/"+v, func(t *testing.T) {
			w := newWorld()
			w.source("src", "builtin:postgres", map[string]string{"debezium.enabled": v})
			w.dest("dst", "builtin:file", nil)
			is.New(t).NoErr(w.check())
		})
	}
	for _, v := range []string{"true", "TRUE", "1", "t", "T", " true "} {
		t.Run("on/"+v, func(t *testing.T) {
			w := newWorld()
			w.source("src", "builtin:postgres", map[string]string{"debezium.enabled": v})
			w.dest("dst", "builtin:kafka", nil)
			wantCode(t, w.check(), CodeEncodeMissing)
		})
	}
}

func TestCheck_EncodeMissing(t *testing.T) {
	for _, v := range []string{"true", " TRUE ", "1", "${DBZ}"} {
		t.Run(v, func(t *testing.T) {
			w := newWorld()
			w.source("src", "builtin:postgres", map[string]string{"debezium.enabled": v})
			w.dest("dst", "builtin:kafka", nil)
			wantCode(t, w.check(), CodeEncodeMissing)
		})
	}
}

func TestCheck_EncodeNotLast(t *testing.T) {
	t.Run("a pipeline processor after a pipeline encoder", func(t *testing.T) {
		w := good()
		w.pipelineProcs("enc", "mask")
		w.dest("dst2", "builtin:kafka", nil)
		w.conns["dst"].ProcessorIDs = nil
		wantCode(t, w.check(), CodeEncodeNotLast)
	})
	t.Run("a processor attached to a destination after a pipeline encoder", func(t *testing.T) {
		w := newWorld()
		w.proc("enc", "builtin:debezium.encode", "")
		w.proc("mask", "builtin:field.set", "")
		w.source("src", "builtin:postgres", nil)
		w.dest("dst", "builtin:kafka", nil, "mask")
		w.pipelineProcs("enc")
		wantCode(t, w.check(), CodeEncodeNotLast)
	})
	t.Run("a processor after the encoder on its own destination", func(t *testing.T) {
		w := newWorld()
		w.proc("enc", "builtin:debezium.encode", "")
		w.proc("mask", "builtin:field.set", "")
		w.source("src", "builtin:postgres", nil)
		w.dest("dst", "builtin:kafka", nil, "enc", "mask")
		wantCode(t, w.check(), CodeEncodeNotLast)
	})
	t.Run("an encoder on the source with pipeline processors after it", func(t *testing.T) {
		w := newWorld()
		w.proc("enc", "builtin:debezium.encode", "")
		w.proc("mask", "builtin:field.set", "")
		w.source("src", "builtin:postgres", nil, "enc")
		w.dest("dst", "builtin:kafka", nil)
		w.pipelineProcs("mask")
		wantCode(t, w.check(), CodeEncodeNotLast)
	})
	t.Run("two encoders: the first is not last", func(t *testing.T) {
		w := newWorld()
		w.proc("e1", "builtin:debezium.encode", "")
		w.proc("e2", "builtin:debezium.encode", "")
		w.source("src", "builtin:postgres", nil)
		w.dest("dst", "builtin:kafka", nil)
		w.pipelineProcs("e1", "e2")
		wantCode(t, w.check(), CodeEncodeNotLast)
	})
}

func TestCheck_EncodeCondition(t *testing.T) {
	w := good()
	w.proc("enc", "builtin:debezium.encode", `{{ eq .Operation "create" }}`)
	wantCode(t, w.check(), CodeEncodeConditionUnsupported)
	// whitespace only is no condition
	w.proc("enc", "builtin:debezium.encode", "  ")
	is.New(t).NoErr(w.check())
}

func TestCheck_Destinations(t *testing.T) {
	t.Run("a destination without the capability", func(t *testing.T) {
		w := good()
		w.conns["dst"].Plugin = "builtin:file"
		wantCode(t, w.check(), CodeEncodeDestinationUnsupported)
	})
	t.Run("a capability declared below the frame version", func(t *testing.T) {
		w := good()
		w.conns["dst"].Plugin = "builtin:kafka-old"
		wantCode(t, w.check(), CodeEncodeDestinationUnsupported)
	})
	t.Run("a plugin the registry does not know fails closed", func(t *testing.T) {
		w := good()
		w.conns["dst"].Plugin = "builtin:renamed-kafka"
		wantCode(t, w.check(), CodeEncodeDestinationUnsupported)
	})
	t.Run("no registry fails closed", func(t *testing.T) {
		w := good()
		w.env.ConnectorPlugin = nil
		wantCode(t, w.check(), CodeEncodeDestinationUnsupported)
	})
	t.Run("a pipeline-level encoder needs every destination capable", func(t *testing.T) {
		w := newWorld()
		w.proc("enc", "builtin:debezium.encode", "")
		w.source("src", "builtin:postgres", nil)
		w.dest("k", "builtin:kafka", nil)
		w.dest("f", "builtin:file", nil)
		w.pipelineProcs("enc")
		wantCode(t, w.check(), CodeEncodeDestinationUnsupported)
	})
	t.Run("a destination-level encoder checks only its own destination", func(t *testing.T) {
		w := newWorld()
		w.proc("enc", "builtin:debezium.encode", "")
		w.source("src", "builtin:postgres", nil)
		w.dest("k", "builtin:kafka", nil, "enc")
		w.dest("f", "builtin:file", nil)
		is.New(t).NoErr(w.check())
	})
	t.Run("the capability is read from the specification, not from settings", func(t *testing.T) {
		w := good()
		w.conns["dst"].Plugin = "builtin:file"
		w.conns["dst"].Config.Settings = map[string]string{"conduit.capability.messages.version": "1"}
		err := w.check()
		// the user-set key does not make the file connector capable; the first
		// refusal is the destination one, and the reserved-prefix one follows
		wantCode(t, err, CodeEncodeDestinationUnsupported)
	})
}

func TestCheck_ReservedCapabilityPrefix(t *testing.T) {
	t.Run("connector setting", func(t *testing.T) {
		w := good()
		w.conns["dst"].Config.Settings = map[string]string{"conduit.capability.messages.version": "1"}
		wantCode(t, w.check(), CodeCapabilityReserved)
	})
	t.Run("source setting", func(t *testing.T) {
		w := good()
		w.conns["src"].Config.Settings["conduit.capability.x"] = "1"
		wantCode(t, w.check(), CodeCapabilityReserved)
	})
	t.Run("dlq setting", func(t *testing.T) {
		w := good()
		w.pl.DLQ.Settings = map[string]string{"conduit.capability.x": "1"}
		wantCode(t, w.check(), CodeCapabilityReserved)
	})
}

func TestCheck_DLQMustHalt(t *testing.T) {
	for name, set := range map[string]func(*pipeline.DLQ){
		"window 0 disables the window": func(d *pipeline.DLQ) { d.WindowSize = 0 },
		"window larger than 1":         func(d *pipeline.DLQ) { d.WindowSize = 10 },
		"threshold above 0":            func(d *pipeline.DLQ) { d.WindowNackThreshold = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			w := good()
			set(&w.pl.DLQ)
			wantCode(t, w.check(), CodeDLQNotHalting)
		})
	}
}

func TestCheck_StandaloneBeforeEncode(t *testing.T) {
	t.Run("an explicit standalone processor on the pipeline", func(t *testing.T) {
		w := good()
		w.proc("sa", "standalone:wasm-thing", "")
		w.pipelineProcs("sa", "mask")
		wantCode(t, w.check(), CodeStandaloneBeforeEncode)
	})
	t.Run("an unprefixed name that resolves to a standalone plugin", func(t *testing.T) {
		w := good()
		w.proc("sa", "wasm-thing", "")
		w.pipelineProcs("sa")
		wantCode(t, w.check(), CodeStandaloneBeforeEncode)
	})
	t.Run("a standalone processor on the source", func(t *testing.T) {
		w := good()
		w.proc("sa", "standalone:x", "")
		w.conns["src"].ProcessorIDs = []string{"sa"}
		wantCode(t, w.check(), CodeStandaloneBeforeEncode)
	})
	t.Run("a standalone processor on the destination before the encoder", func(t *testing.T) {
		w := good()
		w.proc("sa", "standalone:x", "")
		w.conns["dst"].ProcessorIDs = []string{"sa", "enc"}
		wantCode(t, w.check(), CodeStandaloneBeforeEncode)
	})
	t.Run("a standalone processor AFTER the encoder is the not-last rule, not this one", func(t *testing.T) {
		w := good()
		w.proc("sa", "standalone:x", "")
		w.conns["dst"].ProcessorIDs = []string{"enc", "sa"}
		wantCode(t, w.check(), CodeEncodeNotLast)
	})
	t.Run("an unprefixed name the registry cannot place fails closed", func(t *testing.T) {
		w := good()
		w.proc("mystery", "mystery", "")
		w.pipelineProcs("mystery")
		wantCode(t, w.check(), CodeStandaloneBeforeEncode)
	})
	t.Run("no way to place an unprefixed name fails closed", func(t *testing.T) {
		w := good()
		w.proc("plain", "field.set", "") // unprefixed: only the registry can place it
		w.pipelineProcs("plain")
		w.env.ProcessorStandalone = nil
		wantCode(t, w.check(), CodeStandaloneBeforeEncode)
	})
	t.Run("a standalone source connector", func(t *testing.T) {
		w := good()
		w.conns["src"].Plugin = "standalone:pg"
		wantCode(t, w.check(), CodeStandaloneBeforeEncode)
	})
	t.Run("an unprefixed source name that resolves to a standalone plugin", func(t *testing.T) {
		w := good()
		w.conns["src"].Plugin = "pg-plain"
		wantCode(t, w.check(), CodeStandaloneBeforeEncode)
	})
	t.Run("a built-in processor and source start", func(t *testing.T) {
		is.New(t).NoErr(good().check())
	})
}

func TestCheck_LoadErrorsAreNotCodedRefusals(t *testing.T) {
	is := is.New(t)
	w := good()
	delete(w.procs, "mask")
	err := w.check()
	is.True(err != nil)
	_, coded := conduiterr.Get(err)
	is.True(!coded) // a missing processor is a lookup failure, not a placement refusal
	is.True(fmt.Sprint(err) != "")
}

// An encoder somewhere in the pipeline is not enough: every path from a
// Debezium-mode source to every destination needs one (invariant 6).
func TestCheck_EncodeMissingOnSomePath(t *testing.T) {
	t.Run("encoder on kafka, second destination without one", func(t *testing.T) {
		w := newWorld()
		w.proc("enc", "builtin:debezium.encode", "")
		w.source("src", "builtin:postgres", map[string]string{"debezium.enabled": "true"})
		w.dest("dst", "builtin:kafka", nil, "enc")
		w.dest("file", "builtin:file", nil)
		wantCode(t, w.check(), CodeEncodeMissing)
	})
	t.Run("two debezium sources, encoder on only one", func(t *testing.T) {
		w := newWorld()
		w.proc("enc", "builtin:debezium.encode", "")
		w.source("src", "builtin:postgres", map[string]string{"debezium.enabled": "true"}, "enc")
		w.source("src2", "builtin:postgres", map[string]string{"debezium.enabled": "true"})
		w.dest("dst", "builtin:kafka", nil)
		wantCode(t, w.check(), CodeEncodeMissing)
	})
	t.Run("second source is not in debezium mode: no encoder needed on its path", func(t *testing.T) {
		w := newWorld()
		w.proc("enc", "builtin:debezium.encode", "")
		w.source("src", "builtin:postgres", map[string]string{"debezium.enabled": "true"}, "enc")
		w.source("src2", "builtin:postgres", nil)
		w.dest("dst", "builtin:kafka", nil)
		is.New(t).NoErr(w.check())
	})
	t.Run("encoders on every destination cover every source", func(t *testing.T) {
		w := newWorld()
		w.proc("enc1", "builtin:debezium.encode", "")
		w.proc("enc2", "builtin:debezium.encode", "")
		w.source("src", "builtin:postgres", map[string]string{"debezium.enabled": "true"})
		w.source("src2", "builtin:postgres", map[string]string{"debezium.enabled": "true"})
		w.dest("d1", "builtin:kafka", nil, "enc1")
		w.dest("d2", "builtin:kafka", nil, "enc2")
		is.New(t).NoErr(w.check())
	})
}
