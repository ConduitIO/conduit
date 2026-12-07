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
	"runtime/debug"
	"sort"
	"strings"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit/pkg/plugin/connector/builtin"
)

// standaloneRequired lists the required settings of the standalone
// connectors migrate can emit. Their specifications are not compiled into the
// binary, so this table is the list, and a test (emit.TestStandaloneSpecs)
// compares it with the specification pinned in pkg/kcmigrate/emit/testdata.
// mysql: ConduitIO/conduit-connector-mysql v0.6.0.
var standaloneRequired = map[string]map[string][]string{
	pluginMySQL: {"source": {settingDSN, settingTables}, roleDestination: {settingDSN}},
	// elasticsearch: ConduitIO/conduit-connector-elasticsearch v0.6.1. The
	// destination also requires version, which no Kafka Connect key provides:
	// the elasticsearch-sink finisher writes it as a variable.
	pluginElasticsearch: {roleDestination: {"host", "version"}},
}

const (
	roleDestination     = "destination"
	settingDSN          = "dsn"
	pluginMySQL         = "mysql"
	pluginElasticsearch = "elasticsearch"
	settingTables       = "tables"
)

// StandaloneRequired returns the required settings of a standalone connector's
// role, and whether the plugin is known.
func StandaloneRequired(plugin, role string) ([]string, bool) {
	r, ok := standaloneRequired[plugin]
	return r[role], ok
}

// BuiltinRequired returns the required settings of a built-in connector's
// source or destination, from the specification compiled into the binary, or
// of a standalone connector from standaloneRequired.
func BuiltinRequired(plugin, role string) []string {
	name := strings.TrimPrefix(plugin, "builtin:")
	if name == plugin {
		out, _ := StandaloneRequired(plugin, role)
		return out
	}
	for _, c := range builtin.DefaultBuiltinConnectors {
		spec := c.NewSpecification()
		if spec.Name != name {
			continue
		}
		params := spec.SourceParams
		if role == roleDestination {
			params = spec.DestinationParams
		}
		var out []string
		for k, p := range params {
			for _, v := range p.Validations {
				if v.Type() == config.ValidationTypeRequired {
					out = append(out, k)
				}
			}
		}
		sort.Strings(out)
		return out
	}
	return nil
}

// BuiltinDeclares reports whether a built-in connector's source or destination
// declares a setting, from the specification compiled into the binary. A
// standalone connector or an unknown plugin declares nothing.
func BuiltinDeclares(plugin, role, name string) bool {
	n := strings.TrimPrefix(plugin, "builtin:")
	if n == plugin {
		return false
	}
	for _, c := range builtin.DefaultBuiltinConnectors {
		spec := c.NewSpecification()
		if spec.Name != n {
			continue
		}
		params := spec.SourceParams
		if role == roleDestination {
			params = spec.DestinationParams
		}
		_, ok := params[name]
		return ok
	}
	return false
}

// readBuildInfo is where BuiltinConnectorVersion reads the module versions of
// the running binary. It is debug.ReadBuildInfo except in a test that swaps it
// through SetBuildInfoReaderForTest.
var readBuildInfo = debug.ReadBuildInfo

// SetBuildInfoReaderForTest replaces the build-info source BuiltinConnectorVersion
// reads and returns a function that restores it. A `go test` binary carries no
// dependency list, so without it an in-process run resolves every built-in
// connector to its specification's version ("(devel)") while the built binary
// resolves the go.mod version, and the two emit different pipelines (#3658).
// The harness in tests/migrate uses it to give the in-process run the versions
// the built binary has. It is for tests only; production code never calls it.
func SetBuildInfoReaderForTest(f func() (*debug.BuildInfo, bool)) (restore func()) {
	prev := readBuildInfo
	readBuildInfo = f
	return func() { readBuildInfo = prev }
}

// BuiltinConnectorVersion returns the version of a built-in connector compiled
// into the binary, or "" for a standalone connector or an unknown plugin. It
// resolves the version the way the plugin registry does (the module version of
// the build, falling back to the specification's), because that is the version a
// pinned "builtin:<name>@<version>" reference is matched against.
func BuiltinConnectorVersion(plugin string) string {
	n := strings.TrimPrefix(plugin, "builtin:")
	if n == plugin {
		return ""
	}
	for module, c := range builtin.DefaultBuiltinConnectors {
		spec := c.NewSpecification()
		if spec.Name != n {
			continue
		}
		if bi, ok := readBuildInfo(); ok {
			for _, dep := range bi.Deps {
				if dep.Path != module {
					continue
				}
				if dep.Replace != nil {
					return dep.Replace.Version
				}
				return dep.Version
			}
		}
		return spec.Version
	}
	return ""
}
