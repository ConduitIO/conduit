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

package smt_test

import (
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt/smttest"
	"github.com/matryer/is"
)

// TestEnv_UnsupportedClassRefusesEverySMT: without Supported, even an SMT
// that reshapes nothing, one with a registered translator and one with none
// is refused with kc.smt_class_unverified, no translator is consulted, and
// the chain-level entries carry the same code so naming it accepts the chain.
func TestEnv_UnsupportedClassRefusesEverySMT(t *testing.T) {
	is := is.New(t)
	env := sourceEnv
	env.Supported = false
	const code = "kc.smt_class_unverified"
	called := false
	reg := smttest.Registry()
	reg.Transforms[smttest.Drop] = func(*smt.Chain, *smt.SMT) (smt.Result, error) {
		called = true
		return smt.Result{Processors: []smt.Processor{{Plugin: "filter"}}}, nil
	}
	out, ds := apply(t, reg, env,
		"transforms", "a,b,c", "transforms.a.type", smttest.Drop, "transforms.a.predicate", "p",
		"transforms.b.type", smttest.Refuse, "transforms.c.type", "com.example.Custom",
		"predicates", "p", "predicates.p.type", smttest.Always)
	is.True(!called)
	is.Equal(len(out.Processors), 0)
	for _, key := range []string{"transforms", "transforms.a.type", "transforms.a.predicate", "transforms.b.type", "transforms.c.type", "predicates", "predicates.p.type"} {
		e := entry(ds, key)
		is.True(e.Blocking)    // "+key+"
		is.Equal(e.Code, code) // one code names the whole chain
		is.Equal(e.Status, kcmigrate.StatusUnsupported)
	}
	is.True(strings.Contains(entry(ds, "transforms.c.type").Reason, "also has no translation")) // the class's own reason is kept

	// The same chain on a supported class translates.
	out, _ = apply(t, smttest.Registry(), sourceEnv, "transforms", "a", "transforms.a.type", smttest.Drop)
	is.Equal(len(out.Processors), 1)
}

// TestEnv_DebeziumOutputRefusesDataChangingSMTs: with DebeziumOutput set, an
// SMT that changes the key, the value or the topic (or says it writes a
// whole side) is refused with kc.smt_debezium_output and the other links of
// the chain name the same code. A filter changes none and translates.
func TestEnv_DebeziumOutputRefusesDataChangingSMTs(t *testing.T) {
	const code = "kc.smt_debezium_output"
	env := sourceEnv
	env.DebeziumOutput = true
	env.Topic = "orders"
	for name, tt := range map[string]struct {
		class string
		extra []string
		want  bool
	}{
		"value reshape":  {smttest.Split + "$Value", []string{"transforms.t.a", "x"}, true},
		"key reshape":    {smttest.Split + "$Key", []string{"transforms.t.a", "id"}, true},
		"topic rewrite":  {smttest.Route, nil, true},
		"unwrap point":   {smttest.Unwrap, nil, true},
		"filter":         {smttest.Drop, nil, false},
		"no-op":          {smttest.Refuse, nil, false},
		"metadata write": {smttest.Clobber, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			kvs := append([]string{"transforms", "t,k", "transforms.t.type", tt.class, "transforms.k.type", smttest.Drop}, tt.extra...)
			_, ds := apply(t, smttest.Registry(), env, kvs...)
			if !tt.want {
				is.Equal(entry(ds, "transforms.t.type").Status, kcmigrate.StatusTranslated)
				return
			}
			is.Equal(entry(ds, "transforms.t.type").Code, code)
			is.Equal(entry(ds, "transforms.k.type").Code, code) // the filter next to it could translate alone
			is.Equal(entry(ds, "transforms").Code, code)
			is.True(strings.Contains(entry(ds, "transforms.t.type").Reason, "Debezium output encodes from the source's schema"))
		})
	}
}

// TestEnv_ConverterDefaultBlocksATranslatedChain: a chain that translates,
// with a converter that may write a default in place of NULL, emits its
// processors and carries one approximated, blocking kc.smt_converter_default
// entry on transforms, pointing at the first processor. An empty chain and a
// refused chain do not get it (a refused chain has its own entries).
func TestEnv_ConverterDefaultBlocksATranslatedChain(t *testing.T) {
	is := is.New(t)
	const code = "kc.smt_converter_default"
	env := sourceEnv
	env.ConverterDefault = smt.ConverterDefault{Found: "value.converter.replace.null.with.default is not set to false.", Fix: "set value.converter.replace.null.with.default=false."}

	out, ds := apply(t, smttest.Registry(), env, "transforms", "d", "transforms.d.type", smttest.Drop)
	is.Equal(len(out.Processors), 1)
	e := entry(ds, "transforms")
	is.Equal(e.Code, code)
	is.True(e.Blocking)
	is.Equal(e.Status, kcmigrate.StatusApproximated)
	is.Equal(e.Target.ConfigPath, out.Processors[0].Path)
	is.True(strings.Contains(e.Reason, "value.converter.replace.null.with.default is not set to false"))
	is.True(strings.Contains(e.Fix, "set value.converter.replace.null.with.default=false."))
	is.Equal(entry(ds, "transforms.d.type").Status, kcmigrate.StatusTranslated)

	_, ds = apply(t, smttest.Registry(), env, "transforms", "")
	is.Equal(entry(ds, "transforms").Status, kcmigrate.StatusTranslated) // nothing to apply it to

	_, ds = apply(t, smttest.Registry(), env, "transforms", "d,r", "transforms.d.type", smttest.Drop, "transforms.r.type", "com.example.Custom")
	is.Equal(entry(ds, "transforms").Code, "kc.smt_unsupported")
}
