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

package schemaregistry

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/schemaregistry/schemaregistrytest"
	"github.com/matryer/is"
	"github.com/twmb/franz-go/pkg/sr"
)

// TestClient_RegisterSchemaLeavesSubjectConfigAlone pins the Debezium-output
// requirement that Conduit never writes subject configuration on subjects it
// registers into a registry the consumers own: CreateSchema sets compatibility
// NONE on a new subject (a PUT /config request), RegisterSchema must not.
func TestClient_RegisterSchemaLeavesSubjectConfigAlone(t *testing.T) {
	ctx := context.Background()

	run := func(t *testing.T, register func(c *Client, subject string, s sr.Schema) error) []string {
		is := is.New(t)
		rtr := newRoundTripRecorder(http.DefaultTransport)
		c, err := NewClient(log.Nop(),
			sr.HTTPClient(&http.Client{Transport: rtr}),
			sr.URLs(schemaregistrytest.TestSchemaRegistryURL(t)),
		)
		is.NoErr(err)
		id := uniqueID(t)
		subject := "test-register-" + id
		is.NoErr(register(c, subject, sr.Schema{
			Schema: fmt.Sprintf(`{"type":"record","name":"Register_%s","fields":[{"name":"f","type":"int"}]}`, id),
			Type:   sr.TypeAvro,
		}))
		var puts []string
		for _, r := range rtr.Records() {
			if r.Request.Method == http.MethodPut {
				puts = append(puts, r.Request.RequestURI)
			}
		}
		return puts
	}

	t.Run("RegisterSchema", func(t *testing.T) {
		is := is.New(t)
		puts := run(t, func(c *Client, subject string, s sr.Schema) error {
			_, err := c.RegisterSchema(ctx, subject, s)
			return err
		})
		is.Equal(len(puts), 0)
	})

	t.Run("CreateSchema still sets it", func(t *testing.T) {
		is := is.New(t)
		puts := run(t, func(c *Client, subject string, s sr.Schema) error {
			_, err := c.CreateSchema(ctx, subject, s)
			return err
		})
		is.Equal(len(puts), 1)
	})
}
