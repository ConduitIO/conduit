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

package offsets

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/goccy/go-json"
)

// Source names where an offset was read from. The values are the
// --offsets-from flag's.
type Source string

const (
	SourceREST  Source = "rest"
	SourceTopic Source = "topic"
	SourceFile  Source = "file"
)

// ParseSource validates --offsets-from; the empty string is rest.
func ParseSource(s string) (Source, error) {
	switch Source(s) {
	case "", SourceREST:
		return SourceREST, nil
	case SourceTopic, SourceFile:
		return Source(s), nil
	}
	ce := conduiterr.New(kcmigrate.CodeOffsetsUnreachable, fmt.Sprintf("unknown --offsets-from %q", s))
	ce.Suggestion = "use rest (Kafka 3.5+), topic or file. The standalone worker's Java-serialized offset file is not read; export it through REST instead"
	return "", ce
}

// MaxBytes bounds every response and file read.
const MaxBytes = 8 << 20

// Found is the offset of one connector as Kafka Connect stored it.
type Found struct {
	// Source is where it was read from.
	Source Source
	// Topic and Key locate a topic read: the offsets topic and the record key
	// (JSON). Empty for the other sources.
	Topic string
	Key   string
	// Connector is the connector name asked for.
	Connector string
	// Partition is the stored source partition, for example {"server":"x"}.
	Partition json.RawMessage
	// Offset is the stored offset object, byte for byte.
	Offset json.RawMessage
	// State is the connector state (RUNNING, STOPPED, ...) when the source
	// reports it (REST only), else empty.
	State string
}

// Entry is one (partition, offset) pair as the REST endpoint returns it.
type Entry struct {
	Partition json.RawMessage `json:"partition"`
	Offset    json.RawMessage `json:"offset"`
}

// Select picks the connector's offset from the entries. server, when not
// empty, is the Debezium topic.prefix (the partition's "server"); it narrows
// the candidates to the partition of the config at hand. Zero candidates is
// offset_not_found and more than one is ambiguous_partition: never a guess.
func Select(connector, server string, entries []Entry) (Entry, error) {
	var cands []Entry
	for _, e := range entries {
		if isNullOrEmpty(e.Offset) {
			continue // a tombstone or an empty offset is no offset
		}
		if server != "" && partitionServer(e.Partition) != server {
			continue
		}
		cands = append(cands, e)
	}
	switch len(cands) {
	case 0:
		ce := conduiterr.New(kcmigrate.CodeOffsetNotFound, fmt.Sprintf("Kafka Connect holds no offset for connector %q%s", connector, serverSuffix(server)))
		ce.Suggestion = "let the connector commit an offset (it commits one after its first transaction), check the connector name, and check topic.prefix; migrating without an offset re-snapshots, which needs --accept-gaps with --accept-gap-code kc.offsets_not_migrated"
		return Entry{}, ce
	case 1:
		return cands[0], nil
	}
	ce := conduiterr.New(kcmigrate.CodeAmbiguousPartition, fmt.Sprintf("connector %q has an offset under %d source partitions and the config does not say which is current", connector, len(cands)))
	ce.Suggestion = "set topic.prefix (database.server.name) in the connector config to the partition's server, or remove the stale offsets from the offsets topic; the command never picks one"
	return Entry{}, ce
}

func serverSuffix(server string) string {
	if server == "" {
		return ""
	}
	return fmt.Sprintf(" with topic.prefix %q", server)
}

func isNullOrEmpty(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) == 0 || bytes.Equal(t, []byte("null")) || bytes.Equal(t, []byte("{}"))
}

func partitionServer(raw json.RawMessage) string {
	var p struct {
		Server string `json:"server"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return ""
	}
	return p.Server
}

// parseEntries reads {"offsets": [{"partition": {...}, "offset": {...}}]}.
func parseEntries(b []byte) ([]Entry, error) {
	var doc struct {
		Offsets []Entry `json:"offsets"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	return doc.Offsets, nil
}

// ReadFile reads a saved REST export (the body of GET /connectors/{name}/offsets).
func ReadFile(path, connector, server string) (Found, error) {
	f, err := os.Open(path)
	if err != nil {
		return Found{}, unreachable(fmt.Sprintf("cannot read the offsets file: %v", err), "check --offsets-file")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxBytes+1))
	if err != nil {
		return Found{}, unreachable(fmt.Sprintf("cannot read the offsets file: %v", err), "check --offsets-file")
	}
	if len(b) > MaxBytes {
		return Found{}, unreachable("the offsets file is larger than 8 MiB", "export only the connector's offsets: GET /connectors/<name>/offsets")
	}
	entries, err := parseEntries(b)
	if err != nil {
		return Found{}, unreachable(fmt.Sprintf("the offsets file is not a REST offsets response: %v", err), "save the body of GET /connectors/<name>/offsets (Kafka 3.5+) as it is")
	}
	e, err := Select(connector, server, entries)
	if err != nil {
		return Found{}, err
	}
	return Found{Source: SourceFile, Connector: connector, Partition: e.Partition, Offset: e.Offset}, nil
}

// ReadREST reads GET {base}/connectors/{connector}/offsets and the connector's
// state. client may be nil.
func ReadREST(ctx context.Context, client *http.Client, base, connector, server string) (Found, error) {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Found{}, unreachable("--connect-url is not an http(s) URL", "pass the worker's REST URL, for example http://connect:8083")
	}
	root := u.Redacted()
	get := func(suffix string) (int, []byte, error) { return restGet(ctx, client, u, connector, suffix) }

	code, body, err := get("/offsets")
	if err != nil {
		return Found{}, unreachable(fmt.Sprintf("cannot read offsets from %s: %v", root, err), "check --connect-url and that the worker is up")
	}
	if code != http.StatusOK {
		return Found{}, offsetsStatusError(root, connector, code, get)
	}
	entries, err := parseEntries(body)
	if err != nil {
		return Found{}, unreachable(fmt.Sprintf("worker %s returned offsets in a shape this command does not read: %v", root, err), "check that --connect-url is a Kafka Connect worker")
	}
	e, err := Select(connector, server, entries)
	if err != nil {
		return Found{}, err
	}
	found := Found{Source: SourceREST, Connector: connector, Partition: e.Partition, Offset: e.Offset}
	if c, sb, err := get("/status"); err == nil && c == http.StatusOK {
		var st struct {
			Connector struct {
				State string `json:"state"`
			} `json:"connector"`
		}
		if json.Unmarshal(sb, &st) == nil {
			found.State = st.Connector.State
		}
	}
	return found, nil
}

// offsetsStatusError says why GET .../offsets did not answer 200.
func offsetsStatusError(root, connector string, code int, get func(string) (int, []byte, error)) error {
	switch code {
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		// 404 is a missing connector or a worker without the endpoint.
		if c, _, err := get(""); err == nil && c == http.StatusNotFound {
			ce := conduiterr.New(kcmigrate.CodeOffsetNotFound, fmt.Sprintf("worker %s has no connector %q", root, connector))
			ce.Suggestion = "check the connector name; a deleted connector's offsets are read with --offsets-from topic"
			return ce
		}
		return unreachable(fmt.Sprintf("worker %s does not serve GET /connectors/%s/offsets (HTTP %d)", root, connector, code),
			"the endpoint needs Kafka 3.5+; on an older worker read the offsets topic with --offsets-from topic, or save the offsets and use --offsets-from file")
	default:
		return unreachable(fmt.Sprintf("worker %s answered HTTP %d for the offsets of %q", root, code, connector), "check --connect-url and the worker's log")
	}
}

// restGet GETs {base}/connectors/{connector}{suffix}, bounded to MaxBytes.
func restGet(ctx context.Context, client *http.Client, base *url.URL, connector, suffix string) (int, []byte, error) {
	ref := *base
	// Path holds the decoded path and RawPath the encoded one, so the name is
	// escaped exactly once: setting Path to an escaped name makes String()
	// escape the "%" again and the worker is asked for a different connector.
	ref.Path = base.Path + "/connectors/" + connector + suffix
	ref.RawPath = base.EscapedPath() + "/connectors/" + url.PathEscape(connector) + suffix
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ref.String(), nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err // net/http strips a URL password from its errors
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, MaxBytes+1))
	if err != nil {
		return 0, nil, err
	}
	if len(b) > MaxBytes {
		return 0, nil, cerrors.New("response larger than 8 MiB")
	}
	return resp.StatusCode, b, nil
}

func unreachable(msg, fix string) error {
	ce := conduiterr.New(kcmigrate.CodeOffsetsUnreachable, msg)
	ce.Suggestion = fix
	return ce
}
