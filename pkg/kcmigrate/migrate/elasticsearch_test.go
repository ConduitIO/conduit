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
	"context"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/emit"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/yaml/v3"
	"github.com/matryer/is"
)

const esBase = "name=es\nconnector.class=io.confluent.connect.elasticsearch.ElasticsearchSinkConnector\n" +
	"topics=orders\nconnection.url=http://es.internal.example:9200\nwrite.method=upsert\nschema.ignore=true\n" +
	"key.converter=org.apache.kafka.connect.storage.StringConverter\nvalue.converter=org.apache.kafka.connect.json.JsonConverter\n"

func esRunResult(t *testing.T, config string, accept bool, codes ...string) (Result, kcmigrate.ReportConnector, string) {
	t.Helper()
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), e, withValidator(Request{
		ConduitVersion: "v", RequiredSettings: BuiltinRequired, AcceptGaps: accept, AcceptCodes: codes,
		Inputs: []kcmigrate.Input{in("es.properties", config)},
	}))
	if err != nil {
		t.Fatal(err)
	}
	p := ""
	if len(res.Report.Connectors) > 0 && res.Report.Connectors[0].Pipeline != "" {
		p = file(res, res.Report.Connectors[0].Pipeline)
		checkPipeline(t, p)
	}
	return res, res.Report.Connectors[0], p
}

func esRun(t *testing.T, config string) (kcmigrate.ReportConnector, string) {
	t.Helper()
	_, rc, p := esRunResult(t, config, false)
	return rc, p
}

var hostLine = regexp.MustCompile(`(?m)^\s+host: (.*)$`)

func hostOf(p string) string {
	if m := hostLine.FindStringSubmatch(p); m != nil {
		return strings.TrimSpace(m[1])
	}
	return ""
}

// connection.url is checked in one place and rebuilt from its parts: what is
// written is a host the check accepted, or a variable. A URL that could send
// the pipeline elsewhere (userinfo, a fragment, a path, a backslash, an
// escape, a list, whitespace, a newline) is refused with the host left to a
// variable and none of its text reaching the pipeline.
func TestES_HostIsCheckedAndRebuilt(t *testing.T) {
	tests := []struct {
		name, url string
		host      string // want, when written
	}{
		{name: "http", url: "http://es.internal.example:9200", host: "http://es.internal.example:9200"},
		{name: "https", url: "https://es.internal.example:9243", host: "https://es.internal.example:9243"},
		{name: "no scheme is http", url: "es.internal.example:9200", host: "http://es.internal.example:9200"},
		{name: "trailing slash", url: "http://es.internal.example:9200/", host: "http://es.internal.example:9200"},
		{name: "uppercase scheme", url: "HTTPS://es.internal.example", host: "https://es.internal.example"},
		{name: "ipv6", url: "http://[::1]:9200", host: "http://[::1]:9200"},
		{name: "userinfo and fragment", url: "http://a@evil.example:9200/x#"},
		{name: "userinfo only", url: "http://user:pw@es.internal.example:9200"},
		{name: "userinfo that looks like a host", url: "http://good.internal.example:9200@evil.example"},
		{name: "empty fragment", url: "http://es.internal.example:9200#"},
		{name: "fragment host swap", url: "http://es.internal.example#@evil.example"},
		{name: "query", url: "http://es.internal.example:9200?x=1"},
		{name: "path", url: "http://es.internal.example:9200/prefix"},
		{name: "backslash", url: `http://es.internal.example\@evil.example`},
		{name: "percent escape", url: "http://es.internal.example%2eevil.example"},
		{name: "list", url: "http://es1.internal.example:9200,http://es2.internal.example:9200"},
		{name: "inner space", url: "http://es.internal.example :9200"},
		{name: "ftp", url: "ftp://es.internal.example"},
		{name: "bad port", url: "http://es.internal.example:99999"},
		{name: "port with letters", url: "http://es.internal.example:92a0"},
		{name: "host with underscore at the start", url: "http://_es.internal.example"},
		{name: "empty host", url: "http://:9200"},
		{name: "env reference inside text", url: "http://${env:ES_HOST}:9200"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			cfg := strings.Replace(esBase, "connection.url=http://es.internal.example:9200", "connection.url="+tt.url, 1)
			rc, p := esRun(t, cfg)
			e := entryFor(rc, "connection.url")
			host := hostOf(p)
			if tt.host != "" {
				is.Equal(host, tt.host)
				is.True(!e.Blocking)
				return
			}
			is.True(e.Blocking)
			is.Equal(e.Status, kcmigrate.StatusUnsupported)
			is.True(strings.HasPrefix(host, "${KC_ES_DESTINATION_HOST}")) // a variable, never the URL
			is.True(!strings.Contains(p, "evil"))
			is.True(!strings.Contains(e.Reason, tt.url)) // the value is not echoed into the report
		})
	}
}

// A literal credential in connection.url is refused, never translated: the
// Confluent connector ignores it, and the report must not carry it.
func TestES_URLCredentialsNeverReachOutput(t *testing.T) {
	is := is.New(t)
	res, rc, p := esRunResult(t, strings.Replace(esBase, "http://es.internal.example:9200", "http://svc:CANARY-pw-9@es.internal.example:9200", 1), false)
	is.True(entryFor(rc, "connection.url").Blocking)
	for _, f := range res.Files {
		is.True(!strings.Contains(string(f.Content), "CANARY-pw-9"))
	}
	is.True(!strings.Contains(p, "svc"))
}

// The username is a separate setting and is never joined into a URL, so
// reserved characters in it cannot change the host: the host is the one
// written for the URL. Whitespace, a control character and a colon are
// refused.
func TestES_UsernameCannotChangeTheHost(t *testing.T) {
	tests := []struct {
		name, user string
		refused    bool
	}{
		{name: "email", user: "a@example.com"},
		{name: "percent", user: "a%40b"},
		{name: "slash and hash", user: "a/b#c"},
		{name: "space", user: "a b", refused: true},
		{name: "tab", user: "a\tb", refused: true},
		{name: "colon", user: "a:b", refused: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			cfg := esBase + "connection.username=" + strings.ReplaceAll(tt.user, "\t", `\t`) + "\nconnection.password=${env:ES_PASSWORD}\n"
			rc, p := esRun(t, cfg)
			is.Equal(hostOf(p), "http://es.internal.example:9200") // unchanged
			e := entryFor(rc, "connection.username")
			is.Equal(e.Blocking, tt.refused)
			if !tt.refused {
				is.True(strings.Contains(p, "username: "))
			}
		})
	}
	// A newline cannot be in a properties value, but a JSON config can carry
	// one: it is refused too.
	is := is.New(t)
	e, err := rules.Builtin()
	is.NoErr(err)
	res, err := Run(context.Background(), e, withValidator(Request{
		ConduitVersion: "v", RequiredSettings: BuiltinRequired,
		Inputs: []kcmigrate.Input{in("es.json", `{"name":"es","config":{"connector.class":"io.confluent.connect.elasticsearch.ElasticsearchSinkConnector","topics":"orders","connection.url":"http://es.internal.example:9200","connection.username":"a\nb","connection.password":"pw\nx"}}`)},
	}))
	is.NoErr(err)
	rc := res.Report.Connectors[0]
	is.True(entryFor(rc, "connection.username").Blocking)
	is.True(entryFor(rc, "connection.password").Blocking)
	is.True(!strings.Contains(file(res, rc.Pipeline), "pw"))
}

func TestES_PasswordAndReferencesAreVariables(t *testing.T) {
	is := is.New(t)
	rc, p := esRun(t, esBase+"connection.username=${file:/etc/kc/es.properties:user}\nconnection.password=PLACEHOLDER_SECRET_PW\n")
	is.True(!strings.Contains(p, "PLACEHOLDER_SECRET_PW"))
	is.True(strings.Contains(p, "password: ${KC_ES_CONNECTION_PASSWORD}"))
	is.True(strings.Contains(p, "username: ${KC_ES_CONNECTION_USERNAME}"))
	is.True(entryFor(rc, "connection.password").Secret)
	var plaintext bool
	for _, n := range rc.Notes {
		plaintext = plaintext || n.Code == "kc.secret_plaintext"
	}
	is.True(plaintext)
	// A whole reference as the URL becomes a variable too.
	_, p = esRun(t, strings.Replace(esBase, "http://es.internal.example:9200", "${env:ES_URL}", 1))
	is.Equal(hostOf(p), "${ES_URL}")
}

// version has no Kafka Connect counterpart; migrate never probes the cluster.
func TestES_VersionIsAVariableAndBlocks(t *testing.T) {
	is := is.New(t)
	rc, p := esRun(t, esBase)
	is.True(strings.Contains(p, "version: ${KC_ES_ES_VERSION}"))
	n, ok := noteWith(rc, emit.FinishESSink+"/version")
	is.True(ok)
	is.True(n.Blocking)
	is.Equal(n.Code, "kc.setting_required")
	// One note for it: the required-settings pass finds it set.
	count := 0
	for _, n := range rc.Notes {
		if n.Code == "kc.setting_required" && strings.Contains(n.Reason, "version") {
			count++
		}
	}
	is.Equal(count, 1)
}

func TestES_BatchingKeys(t *testing.T) {
	is := is.New(t)
	rc, p := esRun(t, esBase+"batch.size=500\nlinger.ms=20\nbulk.size.bytes=1\nmax.retries=3\nretry.backoff.ms=10\n")
	is.True(strings.Contains(p, `sdk.batch.size: "500"`))
	is.True(strings.Contains(p, "sdk.batch.delay: 20ms"))
	is.True(!strings.Contains(p, "bulkSize"))
	is.True(!strings.Contains(p, "retries"))
	for _, k := range []string{"bulk.size.bytes", "max.retries", "retry.backoff.ms"} {
		is.Equal(entryFor(rc, k).Status, kcmigrate.StatusUnsupported)
		is.True(!entryFor(rc, k).Blocking)
	}
	// Absent batching keys are connector-level default notes, not blocking.
	rc, _ = esRun(t, esBase)
	for _, rule := range []string{"elasticsearch-sink/defaults/batch.size", "elasticsearch-sink/defaults/linger.ms"} {
		n, ok := noteWith(rc, rule)
		is.True(ok)
		is.True(!n.Blocking)
	}
	// Not a number: refused, nothing written.
	rc, p = esRun(t, esBase+"batch.size=0\n")
	is.True(entryFor(rc, "batch.size").Blocking)
	is.True(!strings.Contains(p, "sdk.batch.size"))
}

// behavior.on.malformed.documents warn/ignore and drop.invalid.message=true
// block with kc.target_capability_missing: no per-item nack capability exists.
func TestES_MalformedDocumentsBlockOnCapability(t *testing.T) {
	is := is.New(t)
	for _, extra := range []string{"behavior.on.malformed.documents=warn\n", "behavior.on.malformed.documents=IGNORE\n", "drop.invalid.message=true\n"} {
		rc, p := esRun(t, esBase+extra)
		key := strings.Split(extra, "=")[0]
		e := entryFor(rc, key)
		is.True(e.Blocking)
		is.Equal(e.Code, "kc.target_capability_missing")
		is.True(!strings.Contains(p, "dead-letter-queue")) // no DLQ is invented for it
	}
	for _, extra := range []string{"behavior.on.malformed.documents=fail\n", "drop.invalid.message=false\n"} {
		rc, _ := esRun(t, esBase+extra)
		is.True(!entryFor(rc, strings.Split(extra, "=")[0]).Blocking)
	}
}

func TestES_UnsupportedAndBlockingKeys(t *testing.T) {
	blocking := []string{
		"behavior.on.null.values=delete", "behavior.on.null.values=fail", "schema.ignore=false",
		"use.autogenerated.ids=true", "key.ignore.id.strategy=x", "topic.key.ignore=orders", "topic.schema.ignore=orders",
		"compact.map.entries=true", "external.version.header=v", "behavior.on.version.conflict=ignore",
		"data.stream.type=logs", "data.stream.dataset=x", "external.resource.usage=INDEX", "topic.to.external.resource.mapping=orders:idx",
		"proxy.host=p", "proxy.password=x", "kerberos.user.principal=k", "kerberos.keytab.path=/k", "aws.region=eu",
		"elastic.https.ssl.truststore.location=/t", "elastic.https.ssl.keystore.password=x", "connection.ssl.truststore.path=/t",
		"connection.trust.all.certificates=true", "csfle.enabled=true", "topic.index.map=a:b", "elastic.security.protocol=TLS",
		"write.method=merge", "key.ignore=maybe",
	}
	for _, kv := range blocking {
		t.Run(kv, func(t *testing.T) {
			is := is.New(t)
			cfg := strings.Replace(esBase, "schema.ignore=true\n", "", 1) + kv + "\n"
			if strings.HasPrefix(kv, "write.method") {
				cfg = strings.Replace(cfg, "write.method=upsert\n", "", 1)
			}
			if !strings.HasPrefix(kv, "schema.ignore") {
				cfg += "schema.ignore=true\n"
			}
			rc, _ := esRun(t, cfg)
			key := strings.SplitN(kv, "=", 2)[0]
			e := entryFor(rc, key)
			is.True(e.Blocking)
			is.True(e.Code != "")
			is.True(e.Fix != "")
		})
	}
	rc, p := esRun(t, esBase+"type.name=_doc\nauto.create.indices.at.start=false\nflush.synchronously=true\nconnection.compression=true\nread.timeout.ms=5000\n")
	is.New(t).True(strings.Contains(p, "type: _doc"))
	is.New(t).True(!entryFor(rc, "auto.create.indices.at.start").Blocking)
}

func TestES_SSLWithPlainHTTPIsRefused(t *testing.T) {
	is := is.New(t)
	for _, order := range []string{
		esBase + "elastic.security.protocol=SSL\n",
		"elastic.security.protocol=ssl\n" + esBase,
	} {
		rc, p := esRun(t, order)
		is.True(strings.Contains(p, "host: ${KC_ES_DESTINATION_HOST}")) // not http://
		is.True(!strings.Contains(p, "http://es.internal"))
		n, ok := noteWith(rc, emit.FinishESSink+"/ssl-scheme")
		is.True(ok)
		is.True(n.Blocking)
	}
	_, p := esRun(t, strings.Replace(esBase, "http://", "https://", 1)+"elastic.security.protocol=SSL\n")
	is.Equal(hostOf(p), "https://es.internal.example:9200")
}

func TestES_NoConnectionURLBlocks(t *testing.T) {
	is := is.New(t)
	rc, p := esRun(t, strings.Replace(esBase, "connection.url=http://es.internal.example:9200\n", "", 1))
	n, ok := noteWith(rc, "require-key/connection.url")
	is.True(ok)
	is.Equal(n.Code, "kc.key_required")
	is.True(strings.Contains(p, "host: ${KC_ES_DESTINATION_HOST}"))
}

// Index name: the topic is the index, verbatim. A topic that is not a valid
// index name is a blocking note that --accept-gaps alone does accept.
func TestES_IndexNameNote(t *testing.T) {
	is := is.New(t)
	for _, topics := range []string{"Orders", "orders,Items", "orders+x", "_orders", "-orders"} {
		rc, _ := esRun(t, strings.Replace(esBase, "topics=orders", "topics="+topics, 1))
		n, ok := noteWith(rc, esRuleIndexName)
		is.True(ok)
		is.True(n.Blocking)
	}
	for _, topics := range []string{"orders", "orders.v2,order-items_1"} {
		rc, _ := esRun(t, strings.Replace(esBase, "topics=orders", "topics="+topics, 1))
		_, ok := noteWith(rc, esRuleIndexName)
		is.True(!ok)
	}
	res, _, _ := esRunResult(t, strings.Replace(esBase, "topics=orders", "topics=Orders", 1), true)
	for _, g := range res.Report.AcceptedGaps {
		if g.Code == "kc.output_shape_differs" {
			return
		}
	}
	t.Fatal("--accept-gaps alone should accept the index-name note")
}

func TestES_OpenSearchClassStaysUnsupported(t *testing.T) {
	is := is.New(t)
	res, rc, p := esRunResult(t, "name=os\nconnector.class=io.aiven.kafka.connect.opensearch.OpenSearchSinkConnector\nconnection.url=https://os.internal.example:9200\n", false)
	is.Equal(p, "")
	is.True(!res.OK)
	is.Equal(entryFor(rc, "connection.url").Code, "kc.connector_class_unsupported")
}

// The named acceptance of the two silent-change notes. --accept-gaps alone
// leaves the run failing and the pipeline stopped; a code that is not on the
// report, or a code without --accept-gaps, accepts nothing; the right code
// with --accept-gaps accepts the note and lists it.
func TestES_NamedAcceptance(t *testing.T) {
	const (
		defaultDiffers = "kc.default_differs"
		delivery       = "kc.delivery_semantics_differ"
		shape          = "kc.document_id_differs"
		writeMethod    = "kc.write_method_differs"
	)
	// converters are blocking in the shared rules; every other blocking
	// finding is accepted by --accept-gaps in these runs.
	insertCfg := strings.Replace(esBase, "write.method=upsert", "write.method=INSERT", 1)
	absentCfg := strings.Replace(esBase, "write.method=upsert\n", "", 1)
	avroKey := strings.Replace(esBase, "org.apache.kafka.connect.storage.StringConverter", "io.confluent.connect.avro.AvroConverter", 1)
	ignoreTrue := esBase + "key.ignore=true\n"
	tests := []struct {
		name   string
		config string
		accept []string
		gaps   bool
		wantOK bool
	}{
		{"insert, accept-gaps alone", insertCfg, nil, true, false},
		{"insert, wrong code", insertCfg, []string{defaultDiffers}, true, false},
		{"insert, code without accept-gaps", insertCfg, []string{writeMethod}, false, false},
		{"insert, the old shared codes", insertCfg, []string{delivery, defaultDiffers}, true, false},
		{"insert, named", insertCfg, []string{writeMethod}, true, true},
		{"write.method absent, accept-gaps alone", absentCfg, nil, true, false},
		{"write.method absent, wrong code", absentCfg, []string{delivery, defaultDiffers}, true, false},
		{"write.method absent, named", absentCfg, []string{writeMethod}, true, true},
		{"upsert, accept-gaps alone", esBase, nil, true, true},
		{"avro key, accept-gaps alone", avroKey, nil, true, false},
		{"avro key, wrong code", avroKey, []string{writeMethod}, true, false},
		{"avro key, named", avroKey, []string{shape}, true, true},
		{"key.ignore true, accept-gaps alone", ignoreTrue, nil, true, false},
		{"key.ignore true, named", ignoreTrue, []string{shape}, true, true},
		{"insert and avro key need both codes", strings.Replace(avroKey, "write.method=upsert", "write.method=INSERT", 1), []string{writeMethod}, true, false},
		{"insert and avro key, both codes", strings.Replace(avroKey, "write.method=upsert", "write.method=INSERT", 1), []string{writeMethod, shape}, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			res, rc, _ := esRunResult(t, tt.config, tt.gaps, tt.accept...)
			is.Equal(res.OK, tt.wantOK)
			if tt.wantOK {
				is.Equal(rc.PipelineStatus, kcmigrate.PipelineRunning)
			} else if tt.gaps {
				is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
			}
		})
	}
}

// The document id: only a StringConverter key is the same text in both. The
// worker's converter counts when the connector names none.
func TestES_KeyIDNote(t *testing.T) {
	is := is.New(t)
	rc, _ := esRun(t, esBase)
	_, ok := noteWith(rc, esRuleKeyID)
	is.True(!ok) // string key, key.ignore absent
	for _, conv := range []string{
		"org.apache.kafka.connect.json.JsonConverter", "io.confluent.connect.avro.AvroConverter",
		"org.apache.kafka.connect.converters.LongConverter", "org.apache.kafka.connect.converters.ByteArrayConverter",
	} {
		rc, _ = esRun(t, strings.Replace(esBase, "org.apache.kafka.connect.storage.StringConverter", conv, 1))
		n, ok := noteWith(rc, esRuleKeyID)
		is.True(ok)
		is.True(n.Blocking)
		is.True(strings.Contains(n.Reason, conv))
	}
	rc, _ = esRun(t, strings.Replace(esBase, "key.converter=org.apache.kafka.connect.storage.StringConverter\n", "", 1))
	n, ok := noteWith(rc, esRuleKeyID)
	is.True(ok)
	is.True(strings.Contains(n.Reason, "not set"))
	// The worker's StringConverter stands in for the connector's missing one.
	e, err := rules.Builtin()
	is.NoErr(err)
	res, err := Run(context.Background(), e, withValidator(Request{
		ConduitVersion: "v", RequiredSettings: BuiltinRequired,
		Inputs: []kcmigrate.Input{in("es.properties", strings.Replace(esBase, "key.converter=org.apache.kafka.connect.storage.StringConverter\n", "", 1))},
		Worker: &kcmigrate.Input{Name: "worker.properties", Content: []byte("bootstrap.servers=k.internal.example:9092\nkey.converter=org.apache.kafka.connect.storage.StringConverter\nvalue.converter=org.apache.kafka.connect.json.JsonConverter\n")},
	}))
	is.NoErr(err)
	for _, c := range res.Report.Connectors {
		if c.Name == "es" {
			_, ok := noteWith(c, esRuleKeyID)
			is.True(!ok)
		}
	}
	// key.ignore=true is the note whatever the converter.
	rc, _ = esRun(t, esBase+"key.ignore=TRUE\n")
	_, ok = noteWith(rc, esRuleKeyID)
	is.True(ok)
}

type pinnedES struct {
	Specification struct {
		Destination pinnedRole `yaml:"destination"`
	} `yaml:"specification"`
}

// TestStandaloneSpecs_Elasticsearch pins what the Elasticsearch sink rules
// rely on to the specification of the connector they were written against
// (v0.6.1, committed in emit/testdata): the required settings table of this
// package, and every setting a rule or finisher writes to the destination. A
// connector release that renames one fails this test when its spec is
// re-pinned.
func TestStandaloneSpecs_Elasticsearch(t *testing.T) {
	is := is.New(t)
	b, err := os.ReadFile("../emit/testdata/elasticsearch-v0.6.1.connector.yaml")
	is.NoErr(err)
	var spec pinnedES
	is.NoErr(yaml.Unmarshal(b, &spec))
	dst := spec.Specification.Destination.names()
	got, ok := StandaloneRequired(pluginElasticsearch, "destination")
	is.True(ok)
	is.Equal(got, spec.Specification.Destination.required())

	e, err := rules.Builtin()
	is.NoErr(err)
	checked := 0
	for _, ref := range e.Actions() {
		for _, em := range ref.Emits {
			if em.Plugin != "elasticsearch" || ref.Action.Args["side"] != em.Role {
				continue
			}
			var names []string
			switch ref.Action.Kind {
			case emit.KindSetting, emit.KindList, emit.KindDurationMS:
				names = []string{ref.Action.Args["name"]}
			case emit.KindESHost:
				names = []string{"host"}
			case emit.KindESLogin:
				names = []string{ref.Action.Args["part"]}
			default:
				continue
			}
			for _, n := range names {
				checked++
				is.True(dst[n]) // a setting the pinned elasticsearch destination has
			}
		}
	}
	is.True(checked >= 6) // the walk found the family's rules
	// What the finisher writes directly.
	is.True(dst["version"])
	is.True(dst["sdk.batch.size"])
	// bulkSize and retries are never written: connector#155.
	for _, ref := range e.Actions() {
		is.True(ref.Action.Args["name"] != "bulkSize" && ref.Action.Args["name"] != "retries")
	}
}

// The write-method note is the gate for the key row that does not block on its
// own: it exists, blocks, carries its own code, and lists in acceptedGaps only
// when that code is named. For insert, absent and case variants alike; never
// for upsert.
func TestES_WriteMethodNoteIsTheGate(t *testing.T) {
	is := is.New(t)
	for _, wm := range []string{"INSERT", "insert", " Insert ", ""} {
		cfg := strings.Replace(esBase, "write.method=upsert\n", "", 1)
		if wm != "" {
			cfg += "write.method=" + wm + "\n"
		}
		res, rc, _ := esRunResult(t, cfg, true)
		n, ok := noteWith(rc, esRuleWriteMethod)
		is.True(ok)
		is.True(n.Blocking)
		is.Equal(n.Code, "kc.write_method_differs")
		is.True(!res.OK)
		is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
		for _, g := range res.Report.AcceptedGaps {
			is.True(g.Code != "kc.write_method_differs") // not accepted by the blanket flag
		}
		res, rc, _ = esRunResult(t, cfg, true, "kc.write_method_differs")
		is.True(res.OK)
		is.Equal(rc.PipelineStatus, kcmigrate.PipelineRunning)
		listed := false
		for _, g := range res.Report.AcceptedGaps {
			listed = listed || g.Code == "kc.write_method_differs"
		}
		is.True(listed)
	}
	rc, _ := esRun(t, esBase) // upsert
	_, ok := noteWith(rc, esRuleWriteMethod)
	is.True(!ok)
	// No other note of the run carries the code, so naming it accepts only this.
	rc, _ = esRun(t, strings.Replace(esBase, "write.method=upsert", "write.method=insert", 1))
	count := 0
	for _, n := range rc.Notes {
		if n.Code == "kc.write_method_differs" {
			count++
		}
	}
	is.Equal(count, 1)
}
