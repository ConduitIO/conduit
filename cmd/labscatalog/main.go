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

// Command labscatalog builds, checks and ratchets the labs acceptance listing.
// See package labscatalog for the rules.
//
//	labscatalog gaps     [-register catalog/integrity-gaps.yaml] [-base base.yaml]
//	labscatalog publish  -manifest m.yaml -matrix-dir DIR -runs runs.json -prev docs/catalog/labs-acceptance.json -out-json ... -out-md ...
//	labscatalog check    [-json docs/catalog/labs-acceptance.json] [-md docs/catalog/labs-acceptance.md]
//	labscatalog ratchet  -base base.json -head head.json [-allow-delist]
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/conduitio/conduit/internal/labscatalog"
	"github.com/conduitio/yaml/v3"
	"github.com/goccy/go-json"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: labscatalog gaps|publish|check|ratchet [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "gaps":
		err = gaps(os.Args[2:])
	case "publish":
		err = publish(os.Args[2:])
	case "check":
		err = check(os.Args[2:])
	case "ratchet":
		err = ratchet(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "labscatalog:", err)
		os.Exit(1)
	}
}

func gaps(args []string) error {
	fs := flag.NewFlagSet("gaps", flag.ExitOnError)
	path := fs.String("register", "catalog/integrity-gaps.yaml", "register to validate")
	base := fs.String("base", "", "register before the change; when set, forbidden edits are reported")
	_ = fs.Parse(args)
	head, err := labscatalog.LoadRegister(*path)
	if err != nil {
		return err
	}
	if *base != "" {
		b, err := labscatalog.LoadRegister(*base)
		if err != nil {
			return fmt.Errorf("base: %w", err)
		}
		if p := labscatalog.CheckGapEdit(b, head); len(p) > 0 {
			return fmt.Errorf("forbidden register edits:\n  %s", strings.Join(p, "\n  "))
		}
	}
	open := 0
	for _, g := range head {
		if g.Status == labscatalog.StatusOpen {
			open++
		}
	}
	fmt.Printf("register ok: %d rows, %d open\n", len(head), open)
	return nil
}

func publish(args []string) error {
	fs := flag.NewFlagSet("publish", flag.ExitOnError)
	manifest := fs.String("manifest", "", "manifest.yaml of ConduitIO/labs-acceptance at the runs' head")
	matrixDir := fs.String("matrix-dir", "", "directory holding matrix-<name>/matrix.json per entry")
	runs := fs.String("runs", "", "JSON array of GitHub API run descriptions (one per entry run)")
	registerPath := fs.String("register", "catalog/integrity-gaps.yaml", "integrity-gap register")
	movedPath := fs.String("moved", "catalog/labs-acceptance-moved.yaml", "moved-connector notes")
	prevPath := fs.String("prev", "docs/catalog/labs-acceptance.json", "previous listing; absent means first run")
	outJSON := fs.String("out-json", "docs/catalog/labs-acceptance.json", "listing JSON to write")
	outMD := fs.String("out-md", "docs/catalog/labs-acceptance.md", "listing page to write")
	nowS := fs.String("now", "", "RFC 3339 time to decide staleness at; default the current time")
	_ = fs.Parse(args)

	in, err := loadInput(*manifest, *registerPath, *movedPath, *prevPath, *nowS)
	if err != nil {
		return err
	}
	if err := loadBundles(&in, *matrixDir, *runs); err != nil {
		return err
	}
	l, notes := labscatalog.Publish(in)
	if p := labscatalog.Verify(l, in.Register); len(p) > 0 {
		return fmt.Errorf("the listing is inconsistent: %s", strings.Join(p, "; "))
	}
	jb, err := labscatalog.MarshalListing(l)
	if err != nil {
		return err
	}
	if err := os.WriteFile(*outJSON, jb, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(*outMD, []byte(labscatalog.RenderMarkdown(l)), 0o600); err != nil {
		return err
	}
	for _, n := range notes {
		fmt.Println("note:", n)
	}
	var outs []string
	for o, n := range l.Counts {
		outs = append(outs, fmt.Sprintf("%s=%d", o, n))
	}
	sort.Strings(outs)
	fmt.Printf("%d listed of %d: %s\n", l.Listed, len(l.Connectors), strings.Join(outs, " "))
	return nil
}

// loadInput reads the manifest, register, moved notes and previous listing.
func loadInput(manifest, registerPath, movedPath, prevPath, nowS string) (labscatalog.Input, error) {
	mb, err := os.ReadFile(manifest)
	if err != nil {
		return labscatalog.Input{}, err
	}
	entries, err := labscatalog.ParseManifest(mb)
	if err != nil {
		return labscatalog.Input{}, err
	}
	reg, err := labscatalog.LoadRegister(registerPath)
	if err != nil {
		return labscatalog.Input{}, err
	}
	in := labscatalog.Input{Manifest: entries, ManifestBytes: mb, Register: reg, Bundles: map[string]labscatalog.RunBundle{}, Now: time.Now()}
	if nowS != "" {
		if in.Now, err = time.Parse(time.RFC3339, nowS); err != nil {
			return in, err
		}
	}
	if b, err := os.ReadFile(movedPath); err == nil {
		if err := yaml.Unmarshal(b, &in.Moved); err != nil {
			return in, fmt.Errorf("moved: %w", err)
		}
	}
	// The previous listing is main's committed file: content a reviewed pull request put there. Nothing
	// mutable outside main (a state branch, an artifact) is read for listing status.
	prev, err := readListing(prevPath)
	if err != nil {
		return in, fmt.Errorf("previous listing: %w", err)
	}
	in.Prev = prev
	return in, nil
}

// loadBundles pairs each runnable entry's matrix.json with the API's
// description of the run it names. A missing or unreadable matrix is left out;
// Publish reports the entry as having no run.
func loadBundles(in *labscatalog.Input, matrixDir, runs string) error {
	byID := map[string]labscatalog.RunInfo{}
	if runs != "" {
		rb, err := os.ReadFile(runs)
		if err != nil {
			return err
		}
		var infos []labscatalog.RunInfo
		if err := json.Unmarshal(rb, &infos); err != nil {
			return fmt.Errorf("runs: %w", err)
		}
		for _, r := range infos {
			byID[fmt.Sprint(r.ID)] = r
		}
	}
	in.Earlier = map[string][]labscatalog.RunBundle{}
	for _, e := range in.Manifest {
		if !e.Runnable() {
			continue
		}
		// One directory per run: matrix-<name>/<run id>/matrix.json. The name is restricted to [a-z0-9-] by
		// ParseManifest; the run id directory names are only globbed, and the matrix inside is bound to the API's
		// description of the run it names, never to the directory.
		paths, _ := filepath.Glob(filepath.Join(matrixDir, "matrix-"+e.Name(), "*", "matrix.json"))
		var bundles []labscatalog.RunBundle
		for _, p := range paths {
			f, err := os.Open(p) // #nosec G304 G703 -- see above
			if err != nil {
				continue
			}
			m, derr := labscatalog.DecodeMatrix(f)
			f.Close()
			if derr != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", e.Repo, derr)
				continue
			}
			id := m.RunURL[strings.LastIndex(m.RunURL, "/")+1:]
			bundles = append(bundles, labscatalog.RunBundle{Matrix: m, Run: byID[id]})
		}
		sort.SliceStable(bundles, func(i, j int) bool { return bundles[i].Run.CreatedAt.Before(bundles[j].Run.CreatedAt) })
		if n := len(bundles); n > 0 {
			in.Bundles[e.Repo] = bundles[n-1]
			in.Earlier[e.Repo] = bundles[:n-1]
		}
	}
	return nil
}

func check(args []string) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	jsonPath := fs.String("json", "docs/catalog/labs-acceptance.json", "listing JSON")
	mdPath := fs.String("md", "docs/catalog/labs-acceptance.md", "listing page")
	registerPath := fs.String("register", "catalog/integrity-gaps.yaml", "integrity-gap register")
	_ = fs.Parse(args)
	f, err := os.Open(*jsonPath)
	if err != nil {
		return err
	}
	defer f.Close()
	l, err := labscatalog.DecodeListing(f)
	if err != nil {
		return err
	}
	reg, err := labscatalog.LoadRegister(*registerPath)
	if err != nil {
		return err
	}
	var problems []string
	problems = append(problems, labscatalog.Verify(l, reg)...)
	want, err := labscatalog.MarshalListing(l)
	if err != nil {
		return err
	}
	if got, _ := os.ReadFile(*jsonPath); !bytes.Equal(got, want) {
		problems = append(problems, *jsonPath+" is not in canonical form")
	}
	if got, _ := os.ReadFile(*mdPath); string(got) != labscatalog.RenderMarkdown(l) {
		problems = append(problems, *mdPath+" is not what the JSON renders to")
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s", strings.Join(problems, "\n  "))
	}
	fmt.Printf("listing ok: %d listed of %d\n", l.Listed, len(l.Connectors))
	return nil
}

func ratchet(args []string) error {
	fs := flag.NewFlagSet("ratchet", flag.ExitOnError)
	basePath := fs.String("base", "", "listing before the change")
	headPath := fs.String("head", "", "listing after the change")
	allow := fs.Bool("allow-delist", false, "the change is the de-listing automation's (label delist-bot)")
	_ = fs.Parse(args)
	load := func(p string) (labscatalog.Listing, error) {
		f, err := os.Open(p)
		if err != nil {
			return labscatalog.Listing{}, err
		}
		defer f.Close()
		return labscatalog.DecodeListing(f)
	}
	b, err := load(*basePath)
	if err != nil {
		return err
	}
	h, err := load(*headPath)
	if err != nil {
		return err
	}
	if p := labscatalog.Ratchet(b, h, *allow); len(p) > 0 {
		return fmt.Errorf("%s", strings.Join(p, "\n  "))
	}
	fmt.Printf("ratchet ok: %d listed before, %d after\n", b.Listed, h.Listed)
	return nil
}

// readListing reads a listing; a file that does not exist is nil, not an error.
func readListing(path string) (*labscatalog.Listing, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	l, err := labscatalog.DecodeListing(f)
	if err != nil {
		return nil, err
	}
	return &l, nil
}
