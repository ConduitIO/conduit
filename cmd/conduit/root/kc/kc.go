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

// Package kc holds `conduit kc`, the Kafka Connect tools that are useful
// without switching runtimes: `kc lint` checks connector configs and `kc
// diff` compares two versions of them and checks schema compatibility
// against a Schema Registry. The engines are pkg/kcmigrate/lint and
// pkg/kcmigrate/diff, which share their parsing and rule data with
// `conduit migrate kafka-connect`; this package reads the inputs and renders
// the results. The design is
// docs/design-documents/20261203-kc-lint-and-diff.md.
package kc

import (
	"github.com/conduitio/ecdysis"
)

var (
	_ ecdysis.CommandWithDocs        = (*KCCommand)(nil)
	_ ecdysis.CommandWithSubCommands = (*KCCommand)(nil)
)

// KCCommand is the `conduit kc` group.
type KCCommand struct{}

func (c *KCCommand) Usage() string { return "kc" }

func (c *KCCommand) Docs() ecdysis.Docs {
	return ecdysis.Docs{
		Short: "Lint and diff Kafka Connect connector configs",
		Long: `Offline tools for Kafka Connect connector configs. They need no Conduit server and no
Kafka Connect cluster, and they are useful whether or not you migrate.

  conduit kc lint   check configs for secrets in plain text, typos, dropped records and client override risks
  conduit kc diff   compare two versions of a config and check schema compatibility against a registry`,
	}
}

func (c *KCCommand) SubCommands() []ecdysis.Command {
	return []ecdysis.Command{&LintCommand{}, &DiffCommand{}}
}
