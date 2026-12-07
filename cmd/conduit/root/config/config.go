// Copyright © 2024 Meroxa, Inc.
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

package config

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"strings"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
	"github.com/conduitio/conduit/cmd/conduit/root/run"
	"github.com/conduitio/ecdysis"
	json "github.com/goccy/go-json"
)

var (
	_ cecdysis.CommandWithResult = (*ConfigCommand)(nil)
	_ ecdysis.CommandWithDocs    = (*ConfigCommand)(nil)
	_ ecdysis.CommandWithFlags   = (*ConfigCommand)(nil)
	_ ecdysis.CommandWithConfig  = (*ConfigCommand)(nil)
)

// ConfigCommand shows the effective configuration. With --json it emits the
// shared Result envelope, command "config".
type ConfigCommand struct {
	RunCmd *run.RunCommand
}

func (c *ConfigCommand) Config() ecdysis.Config {
	return c.RunCmd.Config()
}

func (c *ConfigCommand) Flags() []ecdysis.Flag {
	return c.RunCmd.Flags()
}

func (c *ConfigCommand) Docs() ecdysis.Docs {
	return ecdysis.Docs{
		Short: "Shows the configuration to be used when running Conduit.",
		Long: `Conduit will run based on the default configuration jointly with a provided configuration file (optional), 
the set environment variables, and the flags used. This command will show the configuration that will be used.`,
	}
}

// configEntry is one setting: its dotted path (the flag name, for example
// "db.type") and its value.
type configEntry struct {
	path  string
	value any
}

// configSettings is the effective configuration in struct order. It marshals
// as one JSON object keyed by path, in that order, so a script reads
// `.result.config["db.type"]` and the text output keeps its order.
type configSettings []configEntry

func (s configSettings) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, e := range s {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(e.path)
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(e.value)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// configResult is the --json envelope's "result" payload.
type configResult struct {
	Config configSettings `json:"config"`
}

// collectSettings walks v and returns one entry per tagged leaf field. A
// setting with an empty value is left out, and one tagged redact:"true" (the
// API token) reads "[redacted]" whenever it is set, so a secret never appears
// in either output. A value that is a fmt.Stringer (a duration) is reported as
// its string so JSON and text agree; anything else keeps its type (bool, number,
// list of strings).
func collectSettings(v reflect.Value, parentPath string) configSettings {
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}

	var out configSettings
	t := v.Type()
	for i := 0; i < v.NumField(); i++ {
		field := t.Field(i)
		fieldValue := v.Field(i)
		longName := field.Tag.Get("long")

		fullPath := longName
		if parentPath != "" && longName != "" {
			fullPath = parentPath + "." + longName
		}

		if fieldValue.Kind() == reflect.Struct ||
			(fieldValue.Kind() == reflect.Pointer && !fieldValue.IsNil() && fieldValue.Elem().Kind() == reflect.Struct) {
			out = append(out, collectSettings(fieldValue, fullPath)...)
			continue
		}

		if longName == "" {
			continue
		}
		raw := fieldValue.Interface()
		text := fmt.Sprintf("%v", raw)
		if text == "" {
			continue
		}
		if field.Tag.Get("redact") == "true" {
			// Secrets (the API token) never appear in `conduit config`.
			out = append(out, configEntry{path: fullPath, value: "[redacted]"})
			continue
		}
		if _, ok := raw.(fmt.Stringer); ok {
			out = append(out, configEntry{path: fullPath, value: text})
			continue
		}
		if fieldValue.Kind() == reflect.Slice && fieldValue.IsNil() {
			// An unset list is [] in JSON, as the text output prints it, not null.
			raw = reflect.MakeSlice(fieldValue.Type(), 0, 0).Interface()
		}
		out = append(out, configEntry{path: fullPath, value: raw})
	}
	return out
}

func (c *ConfigCommand) Usage() string { return "config" }

// ResultCommand is the envelope's "command" discriminator.
func (c *ConfigCommand) ResultCommand() string { return "config" }

func (c *ConfigCommand) ExecuteWithResult(_ context.Context) (cecdysis.Outcome, error) {
	return cecdysis.Outcome{
		OK:     true,
		Result: configResult{Config: collectSettings(reflect.ValueOf(c.RunCmd.Cfg), "")},
	}, nil
}

// Render prints one "<path>: <value>" line per setting, as `conduit config`
// did before it had --json.
func (c *ConfigCommand) Render(outcome cecdysis.Outcome) string {
	res, ok := outcome.Result.(configResult)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, e := range res.Config {
		fmt.Fprintf(&b, "%s: %v\n", e.path, e.value)
	}
	return b.String()
}
