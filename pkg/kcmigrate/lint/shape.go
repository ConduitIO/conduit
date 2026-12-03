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
// without line continuations turns every base64 line into a key name, so a
// key name is printed only when it has the shape of a real Kafka Connect
// setting name, and is otherwise replaced by a placeholder. Every place that
// renders a key (findings, config paths, messages, suggestions, error
// messages, origins) goes through [KeyLabel] or [SafeOrigin].

const (
	maxKeyLen     = 128
	maxSegmentLen = 24
)

var segmentSplit = regexp.MustCompile(`[._-]+`)

// KeyShape reports whether key looks like a setting name: lowercase letters,
// digits and . _ - only, at most 128 characters, no segment (a run between
// separators) longer than 24 characters, and no long segment that mixes in
// several digits, which is what a hex or base64 run looks like. A base64
// segment of 40 or more characters fails on any of these.
func KeyShape(key string) bool {
	if key == "" || len(key) > maxKeyLen {
		return false
	}
	for _, c := range key {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	for _, seg := range segmentSplit.Split(key, -1) {
		if len(seg) > maxSegmentLen {
			return false
		}
		if len(seg) >= 12 && digits(seg) >= 3 {
			return false
		}
	}
	return true
}

func digits(s string) int {
	n := 0
	for _, c := range s {
		if c >= '0' && c <= '9' {
			n++
		}
	}
	return n
}

// KeyLabel is key as output shows it: the key when it has the shape of a
// setting name, else a placeholder carrying n, a number the caller keeps
// stable within one run (the key's position, or a counter).
func KeyLabel(key string, n int) string {
	if KeyShape(key) {
		return key
	}
	return fmt.Sprintf("<unprintable key #%d>", n)
}

// SafeOrigin returns o without its JSON pointer when any segment of the
// pointer is not a setting-shaped name: the pointer ends in a config key, and
// in a REST export it starts with a connector name. The file and the line
// and column (which are numbers) stay.
func SafeOrigin(o kcmigrate.Origin) kcmigrate.Origin {
	if o.Pointer == "" {
		return o
	}
	for _, seg := range strings.Split(strings.TrimPrefix(o.Pointer, "/"), "/") {
		seg = strings.ReplaceAll(strings.ReplaceAll(seg, "~1", "/"), "~0", "~")
		if !KeyShape(seg) {
			o.Pointer = ""
			return o
		}
	}
	return o
}

// ScrubError makes an error from the input parsers safe to print. Their
// messages quote member names and values from the input and their locations
// are JSON pointers that end in a key, so every quoted string that is not a
// setting-shaped name becomes <not shown>, and so does every pointer segment
// that is not. The code, and so the exit code, are unchanged.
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
		inner := q[1 : len(q)-1]
		if KeyShape(inner) {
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

// scrubLocation keeps the file part of "file#/pointer" and drops the pointer
// segments that are not setting-shaped.
func scrubLocation(loc string) string {
	file, ptr, ok := strings.Cut(loc, "#")
	if !ok {
		return loc
	}
	segs := strings.Split(ptr, "/")
	for i, s := range segs {
		if s == "" {
			continue
		}
		u := strings.ReplaceAll(strings.ReplaceAll(s, "~1", "/"), "~0", "~")
		if !KeyShape(u) {
			segs[i] = "<not shown>"
		}
	}
	return file + "#" + strings.Join(segs, "/")
}
