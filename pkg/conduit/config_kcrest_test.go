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

package conduit

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcrest"
	"github.com/matryer/is"
)

func TestDefaultConfig_KafkaConnectListenerIsOff(t *testing.T) {
	is := is.New(t)
	is.Equal(DefaultConfig().API.KafkaConnect.Address, "")
}

func TestConfigValidate_KafkaConnectBind(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	is.New(t).NoErr(os.WriteFile(tokenFile, []byte(testToken+"\n"), 0o600))

	for _, tc := range []struct {
		name    string
		mutate  func(*Config)
		refused bool
	}{
		{"off", func(*Config) {}, false},
		{"loopback, no token", func(c *Config) { c.API.KafkaConnect.Address = "127.0.0.1:8083" }, false},
		{"all interfaces, no token", func(c *Config) { c.API.KafkaConnect.Address = ":8083" }, true},
		{"LAN address, no token", func(c *Config) { c.API.KafkaConnect.Address = "10.0.0.5:8083" }, true},
		// The refusal does not depend on the HTTP API being enabled: the
		// listener is its own surface.
		{"all interfaces, API disabled, no token", func(c *Config) { c.API.Enabled = false; c.API.KafkaConnect.Address = ":8083" }, true},
		{"all interfaces with token file", func(c *Config) { c.API.KafkaConnect.Address = ":8083"; c.API.TokenFile = tokenFile }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			cfg := DefaultConfigWithBasePath(t.TempDir())
			is.NoErr(os.MkdirAll(cfg.Pipelines.Path, 0o755))
			tc.mutate(&cfg)
			err := cfg.Validate()
			if !tc.refused {
				is.NoErr(err)
				return
			}
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, kcrest.CodeInsecureBind)
			is.Equal(ce.ConfigPath, "api.kafka-connect.address")
			is.True(ce.Suggestion != "")
		})
	}
}

// TestRuntime_KafkaConnectListener runs a real Runtime and talks to the
// listener over a socket: it serves on its own port, not the HTTP API's, and
// the HTTP API does not serve the Connect paths.
func TestRuntime_KafkaConnectListener(t *testing.T) {
	is := is.New(t)
	a := startSecureAPI(t, func(c *Config) { c.API.KafkaConnect.Address = "127.0.0.1:0" })
	kcAddr := waitForAddress(t, a.logs, "kafka connect REST API started")
	is.True(kcAddr != a.httpAddr)

	get := func(addr, path string) (int, string) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+addr+path, nil)
		is.NoErr(err)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		resp, err := http.DefaultClient.Do(req.WithContext(ctx))
		is.NoErr(err)
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		is.NoErr(err)
		return resp.StatusCode, string(b)
	}

	code, body := get(kcAddr, "/")
	is.Equal(code, http.StatusOK)
	is.True(strings.Contains(body, `"kafka_cluster_id":"conduit"`))
	code, body = get(kcAddr, "/connectors")
	is.Equal(code, http.StatusOK)
	is.Equal(strings.TrimSpace(body), "[]")
	code, body = get(kcAddr, "/connector-plugins")
	is.Equal(code, http.StatusOK)
	is.True(strings.Contains(body, "io.debezium.connector.mysql.MySqlConnector"))

	// The main API does not serve Connect paths.
	// (It answers the UI's page for an unknown path, so check the body.)
	_, body = get(a.httpAddr, "/connectors")
	is.True(strings.TrimSpace(body) != "[]")
}

// A loopback-bound listener refuses a request whose Host is not a loopback
// name: that can only be DNS rebinding, a web page reaching the listener
// through an attacker's name that resolves to 127.0.0.1. The check is the main
// API's (apisec.BrowserPolicy), and runs before authentication.
func TestRuntime_KafkaConnectListenerRefusesRebindingHost(t *testing.T) {
	is := is.New(t)
	a := startSecureAPI(t, func(c *Config) { c.API.KafkaConnect.Address = "127.0.0.1:0" })
	kcAddr := waitForAddress(t, a.logs, "kafka connect REST API started")

	send := func(host, origin string) int {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+kcAddr+"/connectors", nil)
		is.NoErr(err)
		req.Host = host
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := http.DefaultClient.Do(req)
		is.NoErr(err)
		defer resp.Body.Close()
		return resp.StatusCode
	}
	is.Equal(send("attacker.example:8083", ""), http.StatusForbidden)
	is.Equal(send("attacker.example", ""), http.StatusForbidden)
	is.Equal(send(kcAddr, "https://attacker.example"), http.StatusForbidden) // a browser origin
	is.Equal(send(kcAddr, ""), http.StatusOK)
	is.Equal(send("localhost:8083", ""), http.StatusOK)
}

func TestRuntime_KafkaConnectListenerOffByDefault(t *testing.T) {
	a := startSecureAPI(t, nil)
	if strings.Contains(a.logs.String(), "kafka connect REST API started") {
		t.Fatal("the listener started without api.kafka-connect.address")
	}
}

func TestConfigValidate_KafkaConnectDeleteMode(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		refused bool
	}{{"refuse", false}, {"soft", false}, {"", true}, {"hard", true}, {"Soft", true}} {
		t.Run(tc.mode, func(t *testing.T) {
			is := is.New(t)
			cfg := DefaultConfigWithBasePath(t.TempDir())
			is.NoErr(os.MkdirAll(cfg.Pipelines.Path, 0o755))
			cfg.API.KafkaConnect.Address = "127.0.0.1:8083"
			cfg.API.KafkaConnect.DeleteMode = tc.mode
			err := cfg.Validate()
			if !tc.refused {
				is.NoErr(err)
				return
			}
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.ConfigPath, "api.kafka-connect.delete-mode")
			is.True(ce.Suggestion != "")
		})
	}
	// The default is the fail-closed mode.
	is.New(t).Equal(DefaultConfig().API.KafkaConnect.DeleteMode, kcrest.DeleteRefuse)
}
