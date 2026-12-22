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

package chaos

import (
	"context"
	"fmt"
	"os"
)

// The "created" lifecycle event SIGKILL case (#3813, oncreated_sigkill_test.go).
// The child opens a real connector.Source over badger with the persister's
// timer set far past the test, so nothing reaches the store on its own. The
// plugin appends a line to the file named by envOnCreatedLog, with an fsync,
// every time it gets the "created" event. Once Open returned and the source
// read its first record, the child prints markerOnCreatedReading and blocks,
// without acking, until the parent kills it.
const (
	envOnCreatedMode = "CONDUIT_CHAOS_ONCREATED_MODE"
	envOnCreatedLog  = "CONDUIT_CHAOS_ONCREATED_LOG"

	markerOnCreatedReading = "ONCREATED_READING"
)

func runChildOnCreated() {
	ctx := context.Background()
	cfg := parseChildEnv()
	logPath := os.Getenv(envOnCreatedLog)
	if logPath == "" {
		fmt.Fprintf(os.Stderr, "%s: missing %s\n", markerFatal, envOnCreatedLog)
		os.Exit(exitBadArgs)
	}

	built, err := buildChild(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", markerFatal, err)
		os.Exit(exitBadArgs)
	}
	built.plugin.onCreated = func() error { return appendSynced(logPath, "created\n") }
	printResumePosition(built.instance)

	if err := built.src.Open(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "%s: source open failed: %v\n", markerFatal, err)
		os.Exit(exitOpenOtherError)
	}
	recs, err := built.src.Read(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: read failed: %v\n", markerFatal, err)
		os.Exit(exitOpenOtherError)
	}
	fmt.Printf("%s %d\n", markerOnCreatedReading, len(recs))
	select {} // the parent SIGKILLs this process
}

// appendSynced appends line to path and fsyncs it, so the line survives a
// SIGKILL of this process the instant the call returns.
func appendSynced(path, line string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // path is the parent test's own t.TempDir file, passed through the child env
	if err != nil {
		return err
	}
	if _, err := f.WriteString(line); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
