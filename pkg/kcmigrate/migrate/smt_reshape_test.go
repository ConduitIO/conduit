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

package migrate

import (
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/matryer/is"
)

// reshapeChain is an ExtractNewRecordState, a ReplaceField exclude and a
// ReplaceField rename on a Debezium Postgres source whose converters keep NULL.
const reshapeChain = "transforms=unwrap,drop,rename\n" +
	"transforms.unwrap.type=io.debezium.transforms.ExtractNewRecordState\ntransforms.unwrap.replace.null.with.default=false\n" +
	"transforms.drop.type=org.apache.kafka.connect.transforms.ReplaceField$Value\ntransforms.drop.exclude=ssn\ntransforms.drop.replace.null.with.default=false\n" +
	"transforms.rename.type=org.apache.kafka.connect.transforms.ReplaceField$Value\ntransforms.rename.renames=note:remark\ntransforms.rename.replace.null.with.default=false\n"

// TestSMT_ReshapeChain_Translates runs the shipped translators (B4b) through
// migrate: the chain writes processors on the source, the exclude covers both
// images, and the entries are translated. The pipeline stays stopped only
// for the connector's own findings.
func TestSMT_ReshapeChain_Translates(t *testing.T) {
	is := is.New(t)
	res := runReal(t, "pg.properties", pgChain(keepNull+reshapeChain), nil, false)
	rc := res.Report.Connectors[0]
	for _, k := range []string{"transforms", "transforms.unwrap.type", "transforms.drop.exclude", "transforms.rename.renames"} {
		is.Equal(entryFor(rc, k).Status, kcmigrate.StatusTranslated) // key k
		is.True(!entryFor(rc, k).Blocking)
	}
	y := file(res, "pipelines/orders-cdc.yaml")
	is.True(strings.Contains(y, "fields: .Payload.After.ssn"))
	is.True(strings.Contains(y, "fields: .Payload.Before.ssn"))
	is.True(strings.Contains(y, "mapping: .Payload.After.note:remark"))
	is.True(strings.Contains(y, "mapping: .Payload.Before.note:remark"))
}

// TestSMT_ReshapeChain_ConverterDefault: the converter default left on
// is kc.smt_converter_default even for a chain that reshapes, and plain
// --accept-gaps does not accept it.
func TestSMT_ReshapeChain_ConverterDefault(t *testing.T) {
	is := is.New(t)
	res := runReal(t, "pg.properties", pgChain(reshapeChain), nil, true) // JsonConverter at its default
	is.True(!res.OK)
	rc := res.Report.Connectors[0]
	e := entryFor(rc, "transforms")
	is.Equal(e.Code, "kc.smt_converter_default")
	is.True(e.Blocking)
}
