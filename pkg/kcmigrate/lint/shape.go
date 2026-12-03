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

package lint

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
)

// Key names are input too. A private key pasted into a .properties file
// without line continuations turns every base64 line into a key name, and a
// short password on a continuation line looks like a perfectly ordinary
// setting name. No shape test can tell them apart, so none is used: a key name
// is printed only when it is, by exact name, a key the rule data knows for the
// connector's class (or the worker or shared rules), or a standard Kafka
// client config under an override prefix. A name in the rule data came from
// the rule data, not from the input. Every other key is "<unknown key #n>",
// with its file and line, everywhere a key is rendered: findings, config
// paths, messages, suggestions, origins, parser errors, --migration-blockers,
// diff changes, --json and MCP.

// KeyLabel is key as output shows it: the key when known (the caller decided,
// from the rule data), else a placeholder carrying n, a number the caller
// keeps stable within one run.
func KeyLabel(known bool, key string, n int) string {
	if known {
		return key
	}
	return fmt.Sprintf("<unknown key #%d>", n)
}

// structural are the JSON member names of the connector wrapper forms and the
// REST export. They are the only names a location or an error message keeps
// besides a known key.
var structural = map[string]bool{
	"config": true, "info": true, "status": true, "tasks": true, "name": true, "type": true, "initial_state": true,
}

// SafeOrigin returns o with every segment of its JSON pointer that is not a
// structural member name, or knownKey, replaced by "<not shown>": the pointer
// ends in a config key, and in a REST export it starts with a connector name.
// The file, line and column stay. knownKey is the key's name when the rule
// data knows it, else "".
func SafeOrigin(o kcmigrate.Origin, knownKey string) kcmigrate.Origin {
	if o.Pointer == "" {
		return o
	}
	o.Pointer = scrubPointer(o.Pointer, knownKey)
	return o
}

func scrubPointer(ptr, knownKey string) string {
	segs := strings.Split(ptr, "/")
	for i, s := range segs {
		if s == "" {
			continue
		}
		u := strings.ReplaceAll(strings.ReplaceAll(s, "~1", "/"), "~0", "~")
		if !structural[u] && (knownKey == "" || u != knownKey) {
			segs[i] = "<not shown>"
		}
	}
	return strings.Join(segs, "/")
}

// ScrubError makes an error from the input parsers safe to print. Their
// messages quote member names and values from the input and their locations
// are JSON pointers that end in a key, so every quoted string that is not a
// structural member name becomes <not shown>, and so does every such pointer
// segment. The code, and so the exit code, are unchanged.
func ScrubError(err error) error {
	ce, ok := conduiterr.Get(err)
	if !ok {
		return err
	}
	loc := ce.ConfigPath
	msg := ce.Message
	body := strings.TrimPrefix(msg, loc+": ")
	prefixed := loc != "" && body != msg
	out := *ce
	out.Message = quoted.ReplaceAllStringFunc(body, func(q string) string {
		if structural[q[1:len(q)-1]] {
			return q
		}
		return `"<not shown>"`
	})
	out.ConfigPath = scrubLocation(loc)
	if prefixed {
		out.Message = out.ConfigPath + ": " + out.Message
	}
	return &out
}

var quoted = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// scrubLocation keeps the file part of "file#/pointer" and scrubs the pointer.
func scrubLocation(loc string) string {
	file, ptr, ok := strings.Cut(loc, "#")
	if !ok {
		return loc
	}
	return file + "#" + scrubPointer(ptr, "")
}

// Plain-name limits, used by [DisplayName] and [ShownClass] for connector and
// class names, which (unlike keys) have no list to be checked against.
const (
	maxSegmentLen = 24
)

var segmentSplit = regexp.MustCompile(`[._-]+`)

func digits(s string) int {
	n := 0
	for _, c := range s {
		if c >= '0' && c <= '9' {
			n++
		}
	}
	return n
}
