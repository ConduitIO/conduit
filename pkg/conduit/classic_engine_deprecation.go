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
	"os"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/yaml/v3"
	"google.golang.org/grpc/codes"
)

// CodeClassicEngineDeprecated is logged as a warning (it is never returned)
// whenever Conduit starts on the classic pipeline engine, whether it is in
// effect by default or was selected with preview.pipeline-arch-v2=false. It is
// the "warn" stage of the schedule decided in
// docs/design-documents/20261203-archv2-default-flip-plan.md (work item W1):
// announced and warned in v0.23, arch-v2 becomes the default in v0.24, the
// classic engine is removed in v0.25, and the preview.pipeline-arch-v2 flag is
// removed in v0.26. Nothing changes in how pipelines run: the warning never
// affects an exit code, a status or engine selection. It is never emitted on
// arch-v2. `conduit doctor` reports the same code (check
// engine.classic_deprecated). See docs/operations/classic-engine-deprecated.md.
var CodeClassicEngineDeprecated = conduiterr.Register("conduit.classic_engine_deprecated", codes.FailedPrecondition)

const (
	// ClassicEngineFlipVersion is the release in which arch-v2 becomes the default.
	ClassicEngineFlipVersion = "v0.24"
	// ClassicEngineRemovalVersion is the release in which the classic engine is removed.
	ClassicEngineRemovalVersion = "v0.25"
	// ClassicEngineFlagRemovalVersion is the release in which
	// --preview.pipeline-arch-v2 is removed.
	ClassicEngineFlagRemovalVersion = "v0.26"
	// ClassicEngineDoc is the runbook keyed on CodeClassicEngineDeprecated.
	ClassicEngineDoc = "docs/operations/classic-engine-deprecated.md"

	// ClassicEngineSourceDefault means nobody chose an engine: classic runs
	// because it is the default.
	ClassicEngineSourceDefault = "default"
	// ClassicEngineSourceExplicit means preview.pipeline-arch-v2 was set to
	// false in the config file, the environment or a flag.
	ClassicEngineSourceExplicit = "explicit"

	// ClassicEngineConfigKey is the config path of the engine switch.
	ClassicEngineConfigKey = "preview.pipeline-arch-v2"

	archV2FlagName = "--" + ClassicEngineConfigKey
	archV2EnvName  = "CONDUIT_PREVIEW_PIPELINE_ARCH_V2"
)

// ClassicEngineMessage is the one-line message of the warning and of the
// doctor check.
const ClassicEngineMessage = "the classic pipeline engine is deprecated: arch-v2 becomes the default in " +
	ClassicEngineFlipVersion + " and the classic engine is removed in " + ClassicEngineRemovalVersion

// ClassicEngineSuggestion is the suggested fix of the warning and of the
// doctor check.
const ClassicEngineSuggestion = "test your pipelines with --preview.pipeline-arch-v2; `conduit pipelines validate --preview.pipeline-arch-v2` reports the batching settings arch-v2 refuses; see " + ClassicEngineDoc + " for the other differences"

// ClassicEngineSource reports whether the classic engine is in effect by
// default or because preview.pipeline-arch-v2 was set explicitly. The parsed
// Config holds a plain bool, so it cannot tell an explicit false from an unset
// value; this looks at the places the value can come from: the command line
// (os.Args), the CONDUIT_PREVIEW_PIPELINE_ARCH_V2 environment variable, and the
// config file at cfg.ConduitCfg.Path (or CONDUIT_CONFIG_PATH). It is best
// effort and errs towards "default": a config file it cannot read or parse is
// not evidence of a choice. An embedder that builds Config in code and sets
// the field to false is reported as "default".
func ClassicEngineSource(cfg Config) string {
	return classicEngineSource(cfg.ConduitCfg.Path, os.LookupEnv, os.Args[1:])
}

func classicEngineSource(configPath string, lookupEnv func(string) (string, bool), args []string) string {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == archV2FlagName || strings.HasPrefix(a, archV2FlagName+"=") {
			return ClassicEngineSourceExplicit
		}
	}
	if v, ok := lookupEnv(archV2EnvName); ok && v != "" {
		return ClassicEngineSourceExplicit
	}
	if v, ok := lookupEnv("CONDUIT_CONFIG_PATH"); ok && v != "" {
		configPath = v
	}
	if configPath == "" {
		return ClassicEngineSourceDefault
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return ClassicEngineSourceDefault
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return ClassicEngineSourceDefault
	}
	for k, v := range doc {
		if !strings.EqualFold(k, "preview") {
			continue
		}
		if preview, ok := v.(map[string]any); ok {
			for pk := range preview {
				if strings.EqualFold(pk, "pipeline-arch-v2") {
					return ClassicEngineSourceExplicit
				}
			}
		}
	}
	return ClassicEngineSourceDefault
}

// warnClassicEngineDeprecated logs CodeClassicEngineDeprecated. The caller
// invokes it only when the classic engine is selected.
func warnClassicEngineDeprecated(ctx context.Context, logger log.CtxLogger, source string) {
	next := "the classic engine is the default; nothing is set. " + ClassicEngineSuggestion
	if source == ClassicEngineSourceExplicit {
		next = "preview.pipeline-arch-v2 is set to false. " + ClassicEngineSuggestion +
			", then remove the setting or set it to true"
	}
	logger.Warn(ctx).
		Str("code", CodeClassicEngineDeprecated.Reason()).
		Str("engine", "classic").
		Str("source", source).
		Str("flip_version", ClassicEngineFlipVersion).
		Str("removal_version", ClassicEngineRemovalVersion).
		Str("flag_removal_version", ClassicEngineFlagRemovalVersion).
		Str("config_path", ClassicEngineConfigKey).
		Str("suggestion", ClassicEngineSuggestion).
		Str("migration_doc", ClassicEngineDoc).
		Msgf("%s (%s; see %s)", ClassicEngineMessage, next, ClassicEngineDoc)
}
