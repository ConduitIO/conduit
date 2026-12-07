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
	"fmt"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/migrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/offsets"
	"github.com/conduitio/conduit/pkg/kcmigrate/preflight"
)

// debeziumPostgresClass is the one connector class whose offset can be
// imported. Every other connector keeps re-snapshotting.
const debeziumPostgresClass = "io.debezium.connector.postgresql.PostgresConnector"

// offsetFlags is the part of the flags that says where offsets are read from.
type offsetFlags struct {
	From             string
	ConnectURL       string
	OffsetsTopic     string
	BootstrapServers string
	OffsetsFile      string
}

// offsetImports reads the Debezium offset of every Debezium Postgres connector
// in the inputs and turns it into the report additions of migrate.Request.
//
// It never substitutes: a connector it cannot read an offset for stops the
// command with a coded error (invariant 3), and an --import-offset that finds
// no Debezium Postgres connector is an error, not a silently ignored flag.
func offsetImports(ctx context.Context, inputs []kcmigrate.Input, format kcmigrate.Format, f offsetFlags) (map[string]migrate.OffsetImport, error) {
	src, err := offsets.ParseSource(f.From)
	if err != nil {
		return nil, err
	}
	conns, err := debeziumPostgresConnectors(inputs, format)
	if err != nil {
		return nil, err
	}
	if len(conns) == 0 {
		ce := conduiterr.New(kcmigrate.CodeInputUnrecognized, "--import-offset was given, but no input is a Debezium Postgres connector ("+debeziumPostgresClass+")")
		ce.Suggestion = "pass the Debezium Postgres connector's config, or drop --import-offset; other connector classes are migrated without an offset"
		return nil, ce
	}
	out := map[string]migrate.OffsetImport{}
	for _, c := range conns {
		found, err := readOffset(ctx, src, f, c)
		if err != nil {
			return nil, err
		}
		o := offsets.Plan(found)
		notes := append([]kcmigrate.Note{}, o.Notes...)
		notes = append(notes, preflight.Notes(preflight.Check(c.Config))...)
		out[c.Name] = migrate.OffsetImport{Resume: o.Resume, Notes: notes}
	}
	return out, nil
}

func readOffset(ctx context.Context, src offsets.Source, f offsetFlags, c kcmigrate.Connector) (offsets.Found, error) {
	server := lastValue(c, "topic.prefix", "database.server.name")
	switch src {
	case offsets.SourceREST:
		if f.ConnectURL == "" {
			return offsets.Found{}, needFlag("--connect-url", "pass the Kafka Connect worker's REST URL, for example --connect-url http://connect:8083")
		}
		return offsets.ReadREST(ctx, nil, f.ConnectURL, c.Name, server)
	case offsets.SourceFile:
		if f.OffsetsFile == "" {
			return offsets.Found{}, needFlag("--offsets-file", "save the body of GET /connectors/"+c.Name+"/offsets and pass its path")
		}
		return offsets.ReadFile(f.OffsetsFile, c.Name, server)
	case offsets.SourceTopic:
		if f.BootstrapServers == "" {
			return offsets.Found{}, needFlag("--bootstrap-servers", "pass the Kafka brokers that hold the offsets topic")
		}
		var brokers []string
		for _, b := range strings.Split(f.BootstrapServers, ",") {
			if b = strings.TrimSpace(b); b != "" {
				brokers = append(brokers, b)
			}
		}
		return offsets.ReadTopic(ctx, offsets.TopicConfig{Brokers: brokers, Topic: f.OffsetsTopic}, c.Name, server)
	}
	return offsets.Found{}, needFlag("--offsets-from", "use rest, topic or file")
}

func needFlag(flag, fix string) error {
	ce := conduiterr.New(kcmigrate.CodeOffsetsUnreachable, fmt.Sprintf("--offsets-from needs %s", flag))
	ce.Suggestion = fix
	return ce
}

// debeziumPostgresConnectors lists the Debezium Postgres connectors of the
// inputs. A connector without a name cannot have its offset looked up.
func debeziumPostgresConnectors(inputs []kcmigrate.Input, format kcmigrate.Format) ([]kcmigrate.Connector, error) {
	var out []kcmigrate.Connector
	for _, in := range inputs {
		cs, err := kcmigrate.ParseConnectors(in, format)
		if err != nil {
			return nil, err
		}
		for _, c := range cs {
			if c.Class != debeziumPostgresClass {
				continue
			}
			if c.Name == "" {
				ce := conduiterr.New(kcmigrate.CodeInputUnrecognized, "a Debezium Postgres connector in "+in.Name+" has no name, so its offset cannot be looked up")
				ce.Suggestion = "set the connector name (name=... or the REST form's top-level name)"
				return nil, ce
			}
			out = append(out, c)
		}
	}
	return out, nil
}

// lastValue returns the value of the last occurrence of the first key that is
// set, as Kafka Connect resolves duplicates (the last wins). The value is
// compared and used as a lookup key, never printed.
func lastValue(c kcmigrate.Connector, keys ...string) string {
	for _, k := range keys {
		for i := len(c.Config) - 1; i >= 0; i-- {
			if c.Config[i].Key == k {
				return c.Config[i].Value.Reveal()
			}
		}
	}
	return ""
}
