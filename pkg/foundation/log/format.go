// Copyright © 2022 Meroxa, Inc.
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

package log

import (
	"io"
	"os"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/rs/zerolog"
)

type Format int

const (
	FormatCLI Format = iota
	FormatJSON
)

// ParseFormat converts a format string into a log Format value.
// returns an error if the input string does not match known values.
func ParseFormat(format string) (Format, error) {
	switch format {
	case "cli":
		return FormatCLI, nil
	case "json":
		return FormatJSON, nil
	default:
		return -1, cerrors.Errorf("unsupported log format: %s", format)
	}
}

// ConsoleTimeFormat is the timestamp layout of the CLI log format. The zone
// offset is a real layout element (-07:00), not literal text, and
// NewConsoleWriter forces the location to UTC, so every timestamp prints as
// e.g. 2026-01-01T00:00:00+00:00 and the offset is always truthful.
const ConsoleTimeFormat = "2006-01-02T15:04:05-07:00"

// NewConsoleWriter returns the CLI-format log writer, writing to out. Timestamps
// are rendered in UTC regardless of the host time zone, so output is stable
// across operators and the printed offset always matches the printed time.
func NewConsoleWriter(out io.Writer) zerolog.ConsoleWriter {
	cw := zerolog.NewConsoleWriter(func(cw *zerolog.ConsoleWriter) { cw.Out = out })
	cw.TimeFormat = ConsoleTimeFormat
	cw.TimeLocation = time.UTC
	return cw
}

// GetWriter returns a writer according to the log Format
func GetWriter(f Format) io.Writer {
	var w io.Writer = os.Stdout
	if f == FormatCLI {
		w = NewConsoleWriter(os.Stdout)
	}
	return w
}
