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

// Package registry is the read-only Schema Registry client behind
// `conduit kc diff --registry-url`. It speaks the Confluent Schema Registry
// REST API, which other registries also implement, and makes exactly three
// kinds of request:
//
//	GET  /subjects/{subject}/versions/latest
//	GET  /config/{subject}?defaultToGlobal=true
//	POST /compatibility/subjects/{subject}/versions/latest?verbose=true
//
// The POST evaluates a candidate schema and registers nothing. There is no
// method that registers, deletes or configures, so the command cannot change
// a registry.
//
// # Invariants
//
//   - Read-only by construction: the client has no method for any other
//     request, and the only non-GET is the compatibility evaluation.
//   - Bounded: every request has a timeout, a response is read through a size
//     limit, redirects are not followed (a redirect is an error, never
//     silently a request to another host), and only http and https are
//     accepted.
//   - Credentials stay out of output: the URL must not carry userinfo, the
//     credential is held unexported and sent only in an Authorization
//     header, and no error message includes it.
//   - Unreachable is never a pass: a transport failure, a 5xx or a redirect
//     is [KindUnreachable]; a 401, 403 or other unexpected status is
//     [KindRejected]. A caller cannot mistake either for "compatible".
//
// The request and response shapes are those of the Confluent Schema Registry
// API reference; they are exercised in this package's tests against an
// httptest server that implements them, not against a live registry.
package registry

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/goccy/go-json"
)

const (
	contentType = "application/vnd.schemaregistry.v1+json"
	schemaAvro  = "AVRO"
	// maxResponse bounds a response body. A schema is kilobytes; a registry
	// that answers with more is not one this command should read.
	maxResponse = 1 << 20
	// maxMessage bounds the registry text kept in a message.
	maxMessage = 500
	// DefaultTimeout bounds one request.
	DefaultTimeout = 10 * time.Second
)

// Kind classifies a client error.
type Kind string

const (
	// KindUnreachable: no usable answer (transport error, timeout, 5xx,
	// redirect, unreadable body).
	KindUnreachable Kind = "unreachable"
	// KindRejected: the registry answered and refused (401, 403, or another
	// unexpected 4xx).
	KindRejected Kind = "rejected"
)

// Error is a client failure. It never contains the credential or the URL's
// userinfo.
type Error struct {
	Kind   Kind
	Status int // HTTP status, 0 for a transport error
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

// Client is a read-only Schema Registry client.
type Client struct {
	base *url.URL
	auth string // an Authorization header value; never printed
	http *http.Client
}

// New validates rawURL and builds a client. auth is an Authorization header
// value (empty for none): "Basic <base64>" or "Bearer <token>". The URL must
// be http or https, must have a host, and must not carry userinfo, a query
// or a fragment.
func New(rawURL, auth string) (*Client, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, cerrors.Errorf("not a URL")
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, cerrors.Errorf("the scheme must be http or https")
	case u.Host == "":
		return nil, cerrors.Errorf("the URL has no host")
	case u.User != nil:
		return nil, cerrors.Errorf("the URL must not contain credentials; pass them with --registry-auth")
	case u.RawQuery != "" || u.Fragment != "":
		return nil, cerrors.Errorf("the URL must not contain a query or a fragment")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return &Client{
		base: u, auth: auth,
		http: &http.Client{
			Timeout: DefaultTimeout,
			// A redirect could send the credential to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// URL returns the registry URL, which has no credentials.
func (c *Client) URL() string { return c.base.String() }

// Latest is the latest registered version of a subject.
type Latest struct {
	Version    int
	SchemaType string // AVRO, PROTOBUF or JSON
}

// Latest returns the latest version of subject, or (nil, nil) when the
// registry has no such subject.
func (c *Client) Latest(ctx context.Context, subject string) (*Latest, error) {
	var out struct {
		Version    int    `json:"version"`
		SchemaType string `json:"schemaType"`
	}
	status, err := c.do(ctx, http.MethodGet, "/subjects/"+url.PathEscape(subject)+"/versions/latest", nil, &out)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, nil //nolint:nilnil // a missing subject is an answer, not an error
	}
	if out.SchemaType == "" {
		out.SchemaType = schemaAvro // the API omits it for Avro
	}
	return &Latest{Version: out.Version, SchemaType: out.SchemaType}, nil
}

// Level returns the compatibility level in force for subject: its own, else
// the global one.
func (c *Client) Level(ctx context.Context, subject string) (string, error) {
	var out struct {
		Level string `json:"compatibilityLevel"`
	}
	status, err := c.do(ctx, http.MethodGet, "/config/"+url.PathEscape(subject)+"?defaultToGlobal=true", nil, &out)
	if err != nil {
		return "", err
	}
	if status == http.StatusNotFound || out.Level == "" {
		return "", &Error{Kind: KindRejected, Status: status, Msg: "the registry returned no compatibility level for " + subject}
	}
	return out.Level, nil
}

// Verdict is the registry's answer to a compatibility evaluation.
type Verdict struct {
	// NoHistory is true when the subject has no version to be compatible
	// with; nothing was evaluated.
	NoHistory  bool
	Compatible bool
	// Messages are the registry's own explanation, bounded.
	Messages []string
}

// Check asks the registry whether schema is compatible with the latest
// version of subject, at the compatibility level the registry has for it.
// schemaType is "" or AVRO for Avro, PROTOBUF or JSON. Nothing is registered.
func (c *Client) Check(ctx context.Context, subject, schema, schemaType string) (Verdict, error) {
	body := map[string]string{"schema": schema}
	if schemaType != "" && schemaType != schemaAvro {
		body["schemaType"] = schemaType
	}
	b, err := json.Marshal(body)
	if err != nil {
		return Verdict{}, &Error{Kind: KindRejected, Msg: "cannot encode the schema"}
	}
	var out struct {
		Compatible bool     `json:"is_compatible"`
		Messages   []string `json:"messages"`
	}
	status, err := c.do(ctx, http.MethodPost, "/compatibility/subjects/"+url.PathEscape(subject)+"/versions/latest?verbose=true", b, &out)
	if err != nil {
		return Verdict{}, err
	}
	if status == http.StatusNotFound {
		return Verdict{NoHistory: true}, nil
	}
	v := Verdict{Compatible: out.Compatible}
	for _, m := range out.Messages {
		if len(v.Messages) == 10 {
			break
		}
		v.Messages = append(v.Messages, truncate(m))
	}
	return v, nil
}

// do performs one request and decodes a 200 body into out. A 404 returns
// (404, nil): the callers treat it as "no such subject". Any other non-200 is
// an error.
func (c *Client) do(ctx context.Context, method, path string, body []byte, out any) (int, error) {
	u := *c.base
	rel, query, _ := strings.Cut(path, "?")
	// path is already escaped by the callers; set RawPath so a subject with
	// a slash stays one segment.
	u.Path, u.RawPath = c.base.Path+mustUnescape(rel), c.base.Path+rel
	u.RawQuery = query
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return 0, &Error{Kind: KindUnreachable, Msg: "cannot build the request"}
	}
	req.Header.Set("Accept", contentType)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	if c.auth != "" {
		req.Header.Set("Authorization", c.auth)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// The error text of net/http can include the URL; the URL has no
		// credentials by construction, but keep the message generic anyway.
		return 0, &Error{Kind: KindUnreachable, Msg: fmt.Sprintf("the registry at %s did not answer: %s", c.base.Host, transportReason(err))}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return 0, &Error{Kind: KindUnreachable, Status: resp.StatusCode, Msg: "the registry's response could not be read"}
	}
	if len(data) > maxResponse {
		return 0, &Error{Kind: KindUnreachable, Status: resp.StatusCode, Msg: fmt.Sprintf("the registry's response is larger than %d bytes", maxResponse)}
	}
	switch {
	case resp.StatusCode == http.StatusOK:
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, &Error{Kind: KindUnreachable, Status: resp.StatusCode, Msg: "the registry's response is not the Schema Registry API's JSON"}
		}
		return resp.StatusCode, nil
	case resp.StatusCode == http.StatusNotFound:
		return resp.StatusCode, nil
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return resp.StatusCode, &Error{Kind: KindUnreachable, Status: resp.StatusCode, Msg: fmt.Sprintf("the registry answered with a redirect (%d), which is not followed", resp.StatusCode)}
	case resp.StatusCode >= 500:
		return resp.StatusCode, &Error{Kind: KindUnreachable, Status: resp.StatusCode, Msg: fmt.Sprintf("the registry failed with status %d%s", resp.StatusCode, registryMessage(data))}
	default:
		return resp.StatusCode, &Error{Kind: KindRejected, Status: resp.StatusCode, Msg: fmt.Sprintf("the registry refused the request with status %d%s", resp.StatusCode, registryMessage(data))}
	}
}

// registryMessage extracts the registry's {"message": ...} text, bounded.
func registryMessage(data []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &e) != nil || e.Message == "" {
		return ""
	}
	return ": " + truncate(e.Message)
}

func truncate(s string) string {
	s = strings.ToValidUTF8(s, "?")
	if len(s) > maxMessage {
		return s[:maxMessage] + "..."
	}
	return s
}

func transportReason(err error) string {
	var ue *url.Error
	if cerrors.As(err, &ue) && ue.Timeout() {
		return "timed out"
	}
	return "connection failed"
}

func mustUnescape(s string) string {
	u, err := url.PathUnescape(s)
	if err != nil {
		return s
	}
	return u
}
