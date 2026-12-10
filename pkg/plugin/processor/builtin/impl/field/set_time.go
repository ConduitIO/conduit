// Copyright © 2026 Meroxa, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package field

import (
	"fmt"
	"reflect"
	"time"

	"github.com/Masterminds/sprig/v3"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/tplerr"
	"google.golang.org/grpc/codes"
)

// CodeSetTimeMissing is raised for a record when a "value" template passes a
// missing or zero time to one of sprig's date functions (date, dateInZone,
// date_in_zone, htmlDate, htmlDateInZone). The time is never defaulted: sprig
// reads a missing metadata key as "", int64 "" is 0, and the template would
// render 1970-01-01 (or, for a string, the current time) with no error, for
// example a topic name built from opencdc.createdAt (#3772). A time that is
// really the Unix epoch fails too: 0 cannot be told from a missing value.
var CodeSetTimeMissing = conduiterr.Register("field.set.time_missing", codes.FailedPrecondition)

// setFuncMap is sprig's function map with the date functions made strict:
// they fail on a missing or zero time instead of rendering the epoch. Every
// other function is sprig's own.
func setFuncMap() map[string]any {
	fm := sprig.FuncMap()
	date := fm["date"].(func(string, any) string)                     //nolint:forcetypeassert // sprig's signature
	inZone := fm["dateInZone"].(func(string, any, string) string)     //nolint:forcetypeassert // sprig's signature
	inZone2 := fm["date_in_zone"].(func(string, any, string) string)  //nolint:forcetypeassert // sprig's signature
	htmlDate := fm["htmlDate"].(func(any) string)                     //nolint:forcetypeassert // sprig's signature
	htmlDateInZone := fm["htmlDateInZone"].(func(any, string) string) //nolint:forcetypeassert // sprig's signature

	fm["date"] = func(layout string, t any) (string, error) {
		if err := requireTime("date", t); err != nil {
			return "", err
		}
		return date(layout, t), nil
	}
	for name, f := range map[string]func(string, any, string) string{"dateInZone": inZone, "date_in_zone": inZone2} {
		fm[name] = func(layout string, t any, zone string) (string, error) {
			if err := requireTime(name, t); err != nil {
				return "", err
			}
			return f(layout, t, zone), nil
		}
	}
	fm["htmlDate"] = func(t any) (string, error) {
		if err := requireTime("htmlDate", t); err != nil {
			return "", err
		}
		return htmlDate(t), nil
	}
	fm["htmlDateInZone"] = func(t any, zone string) (string, error) {
		if err := requireTime("htmlDateInZone", t); err != nil {
			return "", err
		}
		return htmlDateInZone(t, zone), nil
	}
	return fm
}

// requireTime fails when t is nil, an empty string, a zero number or a zero
// time. The message names the function and never the value.
func requireTime(fn string, t any) error {
	if !isMissingTime(t) {
		return nil
	}
	e := conduiterr.New(CodeSetTimeMissing,
		fmt.Sprintf("the %q template passed a missing or zero time to %s", setConfigValue, fn))
	e.ConfigPath = "settings." + setConfigValue
	e.Suggestion = "Route records without a timestamp elsewhere with a condition, or fail them first with an error processor " +
		"(code smt.record_rejected) whose condition checks the timestamp."
	return e
}

func isMissingTime(t any) bool {
	switch v := t.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case time.Time:
		return v.IsZero()
	case *time.Time:
		return v == nil || v.IsZero()
	}
	rv := reflect.ValueOf(t)
	switch rv.Kind() { //nolint:exhaustive // only numbers and pointers matter
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return rv.Uint() == 0
	case reflect.Float32, reflect.Float64:
		return rv.Float() == 0
	case reflect.Pointer:
		return rv.IsNil()
	default:
		return false
	}
}

// execError returns the error of a template execution: the coded error of a
// strict date function as it is, anything else through tplerr.Exec, which
// withholds the values a template function can quote.
func execError(err error) error {
	var ce *conduiterr.ConduitError
	if cerrors.As(err, &ce) && ce.Code.Reason() == CodeSetTimeMissing.Reason() {
		return ce
	}
	return tplerr.Exec(err)
}
