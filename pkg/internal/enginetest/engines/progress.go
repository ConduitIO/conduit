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

package engines

import "reflect"

// enableProgress gives node (a *stream.SourceAckerNode or a *funnel.Worker) the
// per-source recovery-tracker entry the services give it (#2997), so the ack
// path the benchmarks measure includes the per-ack lookup the tracker adds. The
// services do this when they build a run; the drivers here skip the services.
//
// It sets the node's Progress field by reflection, creating the zero value of
// the field's type (a usable *recoverytrack.Source), rather than naming the
// type. bench-engine-ab.sh and the bench-engine workflow build the BASE
// revision with this harness copied over it, and a base that predates the
// tracker has neither the type nor the field: this compiles there and does
// nothing, so the base measures the ack path without the tracker and the head
// with it, which is the comparison the gate is for.
func enableProgress(node any) {
	f := reflect.ValueOf(node).Elem().FieldByName("Progress")
	if f.IsValid() && f.CanSet() && f.Kind() == reflect.Pointer && f.IsNil() {
		f.Set(reflect.New(f.Type().Elem()))
	}
}
