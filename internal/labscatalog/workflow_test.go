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

package labscatalog

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/conduitio/yaml/v3"
	"github.com/matryer/is"
)

const botLogin = "conduit-catalog-bot[bot]"

type wfStep struct {
	Name string            `yaml:"name"`
	ID   string            `yaml:"id"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	With map[string]string `yaml:"with"`
	Env  map[string]string `yaml:"env"`
}

type wfFile struct {
	Permissions map[string]string `yaml:"permissions"`
	Jobs        map[string]struct {
		Permissions map[string]string `yaml:"permissions"`
		Steps       []wfStep          `yaml:"steps"`
	} `yaml:"jobs"`
}

func loadWorkflow(t *testing.T, name string) (wfFile, string) {
	t.Helper()
	raw, err := os.ReadFile("../../.github/workflows/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var w wfFile
	if err := yaml.Unmarshal(raw, &w); err != nil {
		t.Fatal(err)
	}
	return w, string(raw)
}

// TestPublishWorkflowWritesOnlyAsTheApp pins how the nightly authenticates: its
// GITHUB_TOKEN has no write scope, the App token is minted from the two secrets
// with exactly contents and pull-requests write, only the pull request step uses
// it, a missing secret fails the first step, and nothing falls back to
// GITHUB_TOKEN. The test job accepts a change to the listing only from that App.
func TestPublishWorkflowWritesOnlyAsTheApp(t *testing.T) {
	is := is.New(t)
	w, raw := loadWorkflow(t, "labs-acceptance-publish.yml")
	is.Equal(len(w.Permissions), 0) // workflow level: none
	job := w.Jobs["publish"]
	is.Equal(job.Permissions, map[string]string{"contents": "read"})

	steps := job.Steps
	is.True(len(steps) > 0)
	first := steps[0]
	is.Equal(first.Name, "Require the App credentials")
	is.Equal(first.Env["APP_ID"], "${{ secrets.CATALOG_APP_ID }}")
	is.Equal(first.Env["APP_KEY"], "${{ secrets.CATALOG_APP_PRIVATE_KEY }}")
	is.True(strings.Contains(first.Run, "exit 1"))

	var mint, open *wfStep
	for i := range steps {
		switch {
		case strings.HasPrefix(steps[i].Uses, "actions/create-github-app-token@"):
			mint = &steps[i]
		case strings.HasPrefix(steps[i].Uses, "peter-evans/create-pull-request@"):
			open = &steps[i]
		}
	}
	if mint == nil || open == nil {
		t.Fatal("the token mint step or the pull request step is missing")
	}
	is.True(regexp.MustCompile(`^actions/create-github-app-token@[0-9a-f]{40}$`).MatchString(mint.Uses)) // a full SHA, not a tag
	is.Equal(mint.With["app-id"], "${{ secrets.CATALOG_APP_ID }}")
	is.Equal(mint.With["private-key"], "${{ secrets.CATALOG_APP_PRIVATE_KEY }}")
	is.Equal(mint.With["owner"], "ConduitIO")
	is.Equal(mint.With["repositories"], "conduit")
	is.Equal(mint.With["permission-contents"], "write")
	is.Equal(mint.With["permission-pull-requests"], "write")
	for k := range mint.With {
		if strings.HasPrefix(k, "permission-") && k != "permission-contents" && k != "permission-pull-requests" {
			t.Errorf("the App token asks for %s", k)
		}
	}
	is.Equal(open.With["token"], "${{ steps."+mint.ID+".outputs.token }}")

	// No other step uses the App token, and nothing falls back to GITHUB_TOKEN for a write.
	is.Equal(strings.Count(raw, "steps."+mint.ID+".outputs.token"), 1)
	for _, bad := range []string{"github.token ||", "|| github.token", "|| secrets.GITHUB_TOKEN", "secrets.GITHUB_TOKEN ||", "persist-credentials: true"} {
		is.True(!strings.Contains(raw, bad))
	}
	// The workflow and the test job agree on who the bot is.
	_, test := loadWorkflow(t, "test.yml")
	is.True(strings.Contains(test, "github.event.pull_request.user.login == '"+strings.TrimSuffix(botLogin, "")+"'"))
	is.True(!strings.Contains(test, "github.event.pull_request.user.login == 'github-actions[bot]'"))
}
