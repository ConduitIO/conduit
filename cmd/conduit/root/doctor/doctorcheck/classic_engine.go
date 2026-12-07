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

package doctorcheck

import (
	"context"
	"fmt"

	"github.com/conduitio/conduit/pkg/conduit"
	"github.com/conduitio/conduit/pkg/conduit/check"
)

// classicEngineCheck reports the classic pipeline engine deprecation
// (docs/design-documents/20261203-archv2-default-flip-plan.md, work item W1),
// with the same code, message and suggestion `conduit run` logs at start. It
// only appears when the classic engine would run, never on arch-v2, and it
// is always a warning: it never fails doctor or changes its exit code. The
// per-pipeline differences (workers, DLQ batching, ...) are a follow-up; this
// check does not list them yet; its suggestion points at the runbook, which does.
type classicEngineCheck struct {
	cfg conduit.Config
}

func (c classicEngineCheck) Name() string { return NameEngineClassicDeprecated }

func (c classicEngineCheck) Run(context.Context) check.CheckResult {
	source := conduit.ClassicEngineSource(c.cfg)
	how := "it is the default engine"
	if source == conduit.ClassicEngineSourceExplicit {
		how = "preview.pipeline-arch-v2 is set to false"
	}
	return check.CheckResult{
		Status:     check.StatusWarn,
		Category:   CategoryEngine,
		Code:       conduit.CodeClassicEngineDeprecated.Reason(),
		ConfigPath: conduit.ClassicEngineConfigKey,
		Message: fmt.Sprintf("%s (source=%s: %s; the flag is removed in %s; see %s)",
			conduit.ClassicEngineMessage, source, how, conduit.ClassicEngineFlagRemovalVersion, conduit.ClassicEngineDoc),
		Suggestion: conduit.ClassicEngineSuggestion,
	}
}
