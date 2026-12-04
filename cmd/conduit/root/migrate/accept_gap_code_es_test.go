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
	"path/filepath"
	"strings"
	"testing"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
	"github.com/matryer/is"
)

// esSinkJSON returns an Elasticsearch sink config with the given
// write.method, key converter and key.ignore ("" leaves a key out). The
// credentials are references and the topic is a valid index name, so the
// connector-level notes the test looks at are the only ones --accept-gaps
// does not accept.
func esSinkJSON(writeMethod, keyConverter, keyIgnore string) string {
	cfg := `"connector.class": "io.confluent.connect.elasticsearch.ElasticsearchSinkConnector",
"connection.url": "http://es.internal.example:9200",
"connection.username": "app", "connection.password": "${env:ES_PASSWORD}",
"topics": "orders", "schema.ignore": "true",
"key.converter": "` + keyConverter + `",
"value.converter": "org.apache.kafka.connect.json.JsonConverter"`
	if writeMethod != "" {
		cfg += `, "write.method": "` + writeMethod + `"`
	}
	if keyIgnore != "" {
		cfg += `, "key.ignore": "` + keyIgnore + `"`
	}
	return `{"name": "orders-es", "config": {` + cfg + `}}`
}

// The Elasticsearch sink notes that report a silent change of stored data
// need their code named, per code: --accept-gaps alone leaves the run failing
// (exit 2), a code that is not on the report does not help, a code without
// --accept-gaps accepts nothing, and every such note on the report must be
// named.
func TestKafkaConnect_AcceptGapCode_ElasticsearchSink(t *testing.T) {
	const (
		str            = "org.apache.kafka.connect.storage.StringConverter"
		avro           = "io.confluent.connect.avro.AvroConverter"
		defaultDiffers = "kc.default_differs"
		deliveryDiffer = "kc.delivery_semantics_differ"
		writeMethod    = "kc.write_method_differs"
		shapeDiffers   = "kc.document_id_differs"
	)
	tests := []struct {
		name   string
		config string
		accept []string
		gaps   bool
		wantOK bool
	}{
		{"upsert, string key, accept-gaps alone", esSinkJSON("upsert", str, ""), nil, true, true},
		{"insert, accept-gaps alone", esSinkJSON("insert", str, ""), nil, true, false},
		{"insert, the old shared codes", esSinkJSON("insert", str, ""), []string{defaultDiffers, deliveryDiffer}, true, false},
		{"insert, code without accept-gaps", esSinkJSON("insert", str, ""), []string{writeMethod}, false, false},
		{"insert, named", esSinkJSON("insert", str, ""), []string{writeMethod}, true, true},
		{"write.method absent, accept-gaps alone", esSinkJSON("", str, ""), nil, true, false},
		{"write.method absent, named", esSinkJSON("", str, ""), []string{writeMethod}, true, true},
		{"avro key, accept-gaps alone", esSinkJSON("upsert", avro, ""), nil, true, false},
		{"avro key, named", esSinkJSON("upsert", avro, ""), []string{shapeDiffers}, true, true},
		{"key.ignore true, accept-gaps alone", esSinkJSON("upsert", str, "true"), nil, true, false},
		{"key.ignore true, named", esSinkJSON("upsert", str, "true"), []string{shapeDiffers}, true, true},
		{"insert and avro key, one code", esSinkJSON("insert", avro, ""), []string{writeMethod}, true, false},
		{"insert and avro key, both codes", esSinkJSON("insert", avro, ""), []string{writeMethod, shapeDiffers}, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			dir := t.TempDir()
			p := writeFile(t, dir, "orders.json", tt.config)
			args := []string{p, "--out=" + filepath.Join(dir, "out")}
			if tt.gaps {
				args = append(args, "--accept-gaps")
			}
			for _, c := range tt.accept {
				args = append(args, "--accept-gap-code", c)
			}
			r := execute(t, "", args...)
			is.NoErr(r.err)
			code, recorded := cecdysis.ResultExitCode(r.cmd)
			if tt.wantOK {
				is.True(!recorded) // exit 0
				return
			}
			is.True(recorded && code == 2)
			if tt.gaps {
				is.True(strings.Contains(r.stdout, "--accept-gap-code")) // the output says how to accept it
			}
		})
	}
}
