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

package standalone

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conduitio/conduit-connector-protocol/pconnector"
	v2 "github.com/conduitio/conduit-connector-protocol/pconnector/v2"
	v3 "github.com/conduitio/conduit-connector-protocol/pconnector/v3"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/metrics"
	condprom "github.com/conduitio/conduit/pkg/foundation/metrics/prometheus"
	"github.com/goccy/go-json"
	"github.com/matryer/is"
	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"go.uber.org/mock/gomock"
)

// freshMetrics registers a fresh backend and returns a function reading the
// conduit_plugin_protocol_deprecated value for the given label values (-1 if
// the series is absent). Register before any WithValues call under test.
func freshMetrics(t *testing.T) func(plugin, version, protocol string) float64 {
	t.Helper()
	reg := condprom.NewRegistry(nil)
	metrics.Register(reg)
	promReg := promclient.NewRegistry()
	if err := promReg.Register(reg); err != nil {
		t.Fatal(err)
	}
	return func(plugin, version, protocol string) float64 {
		families, err := promReg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range families {
			if f.GetName() != "conduit_plugin_protocol_deprecated" {
				continue
			}
			for _, m := range f.GetMetric() {
				got := map[string]string{}
				for _, l := range m.GetLabel() {
					got[l.GetName()] = l.GetValue()
				}
				if got["plugin"] == plugin && got["plugin_version"] == version && got["protocol_version"] == protocol {
					return m.GetGauge().GetValue()
				}
			}
		}
		return -1
	}
}

func logLines(buf *bytes.Buffer) []map[string]any {
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if l == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			panic(err)
		}
		out = append(out, m)
	}
	return out
}

func TestObserveProtocol_WarnsOncePerPluginForDeprecated(t *testing.T) {
	is := is.New(t)
	value := freshMetrics(t)
	var buf bytes.Buffer
	r := NewRegistry(log.New(zerolog.New(&buf)), "")
	ctx := context.Background()

	r.observeProtocol(ctx, "old-plugin", "v1.2.3", "/plugins/old", v2.Version)
	r.observeProtocol(ctx, "old-plugin", "v1.2.3", "/plugins/old", v2.Version) // reload: no second warning
	r.observeProtocol(ctx, "old-plugin", "v1.2.4", "/plugins/old2", v2.Version)

	lines := logLines(&buf)
	is.Equal(len(lines), 2) // one per plugin version, none for the repeat
	w := lines[0]
	is.Equal(w["level"], "warn")
	is.Equal(w["code"], CodeProtocolDeprecated.Reason())
	is.Equal(w["plugin_name"], "old-plugin")
	is.Equal(w["plugin_version"], "v1.2.3")
	is.Equal(w["protocol_version"], float64(2))
	is.Equal(w["removal_release"], "v0.24")
	is.Equal(w["migration_doc"], ProtocolMigrationDoc)

	is.Equal(value("old-plugin", "v1.2.3", "2"), 1.0)
	is.Equal(value("old-plugin", "v1.2.4", "2"), 1.0)
}

func TestObserveProtocol_CurrentVersionIsSilent(t *testing.T) {
	is := is.New(t)
	value := freshMetrics(t)
	var buf bytes.Buffer
	r := NewRegistry(log.New(zerolog.New(&buf)), "")

	r.observeProtocol(context.Background(), "new-plugin", "v2.0.0", "/plugins/new", v3.Version)
	r.observeProtocol(context.Background(), "unknown", "v0", "/plugins/x", 0)

	is.Equal(buf.Len(), 0) // no warning for the current version or an unknown one
	is.Equal(value("new-plugin", "v2.0.0", "3"), 0.0)
	is.Equal(value("unknown", "v0", "0"), -1.0) // no series for an unknown version
}

// TestDispenser_NegotiatedProtocolVersion drives real negotiation through the
// dispenser: the value read after the plugin's life ended is the one the
// plugin negotiated.
func TestDispenser_NegotiatedProtocolVersion(t *testing.T) {
	for _, tc := range []struct {
		version    int
		deprecated bool
	}{{v2.Version, true}, {v3.Version, false}} {
		t.Run(fmt.Sprintf("v%d", tc.version), func(t *testing.T) {
			is := is.New(t)
			d, specifier, _, _ := newTestDispenser(t, zerolog.Nop(), tc.version)
			disp := d.(*Dispenser)
			is.Equal(disp.NegotiatedProtocolVersion(), 0) // not dispensed yet

			specifier.EXPECT().Specify(gomock.Any(), gomock.Any()).
				Return(pconnector.SpecifierSpecifyResponse{}, nil)
			sp, err := d.DispenseSpecifier()
			is.NoErr(err)
			_, err = sp.Specify(context.Background(), pconnector.SpecifierSpecifyRequest{})
			is.NoErr(err)

			is.Equal(disp.NegotiatedProtocolVersion(), tc.version)
			is.Equal(protocolDeprecated(disp.NegotiatedProtocolVersion()), tc.deprecated)
		})
	}
}

// TestRegistryInit_TestPluginIsNotDeprecated loads the real test plugin
// binary, built against the current protocol, and expects no warning.
func TestRegistryInit_TestPluginIsNotDeprecated(t *testing.T) {
	is := is.New(t)
	var buf bytes.Buffer
	r := NewRegistry(log.New(zerolog.New(&buf)), testPluginDir)
	r.Init(context.Background(), "localhost:0", 1024)
	is.True(len(r.List()) > 0)
	for _, l := range logLines(&buf) {
		is.True(l["code"] != CodeProtocolDeprecated.Reason())
	}
}

// writeProtocolPlugin writes an executable into a fresh plugin directory that
// runs the test plugin offering only the given protocol version.
func writeProtocolPlugin(t *testing.T, protocol int) string {
	t.Helper()
	main, err := filepath.Abs(filepath.Join(testPluginDir, "testplugin", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nCONDUIT_TEST_PLUGIN_PROTOCOL=%d exec go run %q\n", protocol, main)
	if err := os.WriteFile(filepath.Join(dir, "plugin.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestRegistryInit_RealPluginNegotiatingOldProtocol goes through the
// Registry's plugin-load path with a real plugin process that offers only v1
// or v2, and asserts the warning and gauge come out of Init. It fails if the
// observeProtocol call in loadPlugins is removed.
func TestRegistryInit_RealPluginNegotiatingOldProtocol(t *testing.T) {
	for _, tc := range []struct {
		protocol int
		removal  string
	}{{2, "v0.24"}, {1, "v0.25"}} {
		t.Run(fmt.Sprintf("v%d", tc.protocol), func(t *testing.T) {
			is := is.New(t)
			value := freshMetrics(t)
			var buf bytes.Buffer
			r := NewRegistry(log.New(zerolog.New(&buf)), writeProtocolPlugin(t, tc.protocol))
			r.Init(context.Background(), "localhost:0", 1024)
			is.Equal(len(r.List()), 1)

			var warns []map[string]any
			for _, l := range logLines(&buf) {
				if l["code"] == CodeProtocolDeprecated.Reason() {
					warns = append(warns, l)
				}
			}
			is.Equal(len(warns), 1)
			is.Equal(warns[0]["plugin_name"], testPluginName)
			is.Equal(warns[0]["plugin_version"], testPluginVersion)
			is.Equal(warns[0]["protocol_version"], float64(tc.protocol))
			is.Equal(warns[0]["removal_release"], tc.removal)
			is.Equal(value(testPluginName, testPluginVersion, fmt.Sprint(tc.protocol)), 1.0)
		})
	}
}
