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

package steps

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeGo puts a `go` on PATH that prints progress to stderr and a result to
// stdout, the way the real tool does on a cold module cache.
func fakeGo(t *testing.T, stdout string, exit string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script stand-in for go")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\necho 'go: downloading github.com/conduitio/conduit-connector-sdk v0.18.1' >&2\n"
	if stdout != "" {
		script += "echo '" + stdout + "'\n"
	}
	script += "exit " + exit + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A cold module cache makes go print "go: downloading ..." on stderr. That
// must not end up in the captured result: it used to, and the version read
// back from tools/go.mod became "go: downloading ...\nv0.18.1".
func TestRunGo_StderrNotInOutput(t *testing.T) {
	fakeGo(t, "v0.18.1", "0")

	out, err := runGo(context.Background(), t.TempDir(), "list")
	require.NoError(t, err)
	assert.Equal(t, "v0.18.1\n", out)
}

func TestRunGo_FailureKeepsStderrInError(t *testing.T) {
	fakeGo(t, "", "1")

	_, err := runGo(context.Background(), t.TempDir(), "list")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "go: downloading")
}

func TestParseModuleVersion(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "v0.18.1\n", want: "v0.18.1"},
		{in: "v0.0.0-20260706201446-f0a921348800", want: "v0.0.0-20260706201446-f0a921348800"},
		{in: "", wantErr: true},
		{in: "go: downloading x v1.0.0\nv0.18.1\n", wantErr: true},
		{in: "v0.18.1\nv0.18.2\n", wantErr: true},
		{in: "not-a-version", wantErr: true},
	}
	for _, tt := range tests {
		got, err := parseModuleVersion(tt.in)
		if tt.wantErr {
			assert.Error(t, err, "input %q", tt.in)
			continue
		}
		require.NoError(t, err, "input %q", tt.in)
		assert.Equal(t, tt.want, got)
	}
}
