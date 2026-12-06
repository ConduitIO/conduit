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

// Package connectrest is the small Kafka Connect REST client of `conduit
// migrate kafka-connect --cutover`: the calls that stop a Debezium connector
// and observe that it has stopped.
//
// It reads, validates, stops and deletes (the cutover only stops: it refuses
// a worker older than Kafka 3.5, whose only stop is a delete; Delete is for
// tests); it never creates, updates, resumes or patches a connector. Validate
// is PUT /connector-plugins/<class>/config/validate, which changes nothing.
// Putting Debezium back is the operator's runbook, gated by --check-rollback,
// so this client has no verb for it.
//
// # Invariants
//
// Invariant 3: "stopped" is established by observation, never assumed. Kafka
// Connect 4.0.0 reports the connector STOPPED while its task is still RUNNING
// for a moment after PUT /stop (observed against Debezium 3.2.4), so
// [Client.WaitStopped] requires STOPPED and an empty task list. A worker that
// does not answer, answers with an unexpected shape or answers 5xx is an
// error, not "stopped".
package connectrest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/goccy/go-json"
)

// stateStopped is Kafka Connect's state of a stopped connector.
const stateStopped = "STOPPED"

// MaxBytes bounds every response.
const MaxBytes = 8 << 20

// Client talks to one Kafka Connect worker.
type Client struct {
	raw  string
	base *url.URL
	http *http.Client
}

// New returns a client for the worker at base (http or https). hc may be nil.
func New(base string, hc *http.Client) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, unreachable("--connect-url is not an http(s) URL", "pass the worker's REST URL, for example http://connect:8083")
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{raw: base, base: u, http: hc}, nil
}

func unreachable(msg, fix string) error {
	ce := conduiterr.New(kcmigrate.CodeOffsetsUnreachable, msg)
	ce.Suggestion = fix
	return ce
}

// URL is the worker URL as given, credentials included; never print it.
func (c *Client) URL() string { return c.raw }

// Redacted is the worker's URL without a password, for messages.
func (c *Client) Redacted() string { return c.base.Redacted() }

// do sends a request for /connectors/<name><suffix> (or the root when name is
// empty) and returns the status and the bounded body. The name is escaped once:
// Path holds the decoded name and RawPath the encoded one.
func (c *Client) do(ctx context.Context, method, name, suffix string) (int, []byte, error) {
	// Invariant 3: a destructive call goes only to the connector named. The
	// cutover repeats this check in Prepare, where guardmut covers it.
	if name != "" {
		if err := CheckName(name); err != nil {
			return 0, nil, nameError{err}
		}
	}
	ref := *c.base
	if name == "" {
		ref.Path = c.base.Path + "/"
		ref.RawPath = ""
	} else {
		ref.Path = c.base.Path + "/connectors/" + name + suffix
		ref.RawPath = c.base.EscapedPath() + "/connectors/" + url.PathEscape(name) + suffix
	}
	req, err := http.NewRequestWithContext(ctx, method, ref.String(), nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := c.http.Do(req)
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

// CheckName refuses a connector name that does not stay one path segment under
// every normaliser: a "/" or a backslash, a "." or ".." element (url.PathEscape
// leaves dots alone, and whether a worker's Jetty resolves them is not ours to
// rely on), any control character, or nothing at all. Stop and Delete go
// through do, so a name that climbs out of /connectors never reaches the wire.
func CheckName(name string) error {
	bad := name == "" || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") || name == "." ||
		strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || r == 0x2028 || r == 0x2029 })
	if !bad {
		return nil
	}
	ce := conduiterr.New(kcmigrate.CodeConnectorNameInvalid, fmt.Sprintf("the connector name %s cannot be sent to Kafka Connect: it has a path separator, a \"..\" or a control character", quote(name)))
	ce.Suggestion = "check the connector name; nothing was sent to the worker"
	return ce
}

// nameError marks the coded refusal of an unsafe name on its way out of do, so
// fail does not re-wrap it as a worker that could not be reached.
type nameError struct{ error }

func (e nameError) Unwrap() error { return e.error }

func quote(s string) string {
	r := []rune(s)
	if len(r) > 64 {
		return strconv.Quote(string(r[:64])) + "…"
	}
	return strconv.Quote(s)
}

func (c *Client) fail(op string, err error) error {
	var ne nameError
	if cerrors.As(err, &ne) { // already coded (an unsafe connector name): keep its code
		return ne.error
	}
	return unreachable(fmt.Sprintf("Kafka Connect %s: %v", op, err), "check --connect-url and that the worker is up")
}

func (c *Client) unexpected(op string, code int) error {
	return unreachable(fmt.Sprintf("Kafka Connect %s answered HTTP %d", op, code), "check the worker's log")
}

// Version returns the worker's Kafka version (GET /).
func (c *Client) Version(ctx context.Context) (string, error) {
	code, b, err := c.do(ctx, http.MethodGet, "", "")
	if err != nil {
		return "", c.fail("version", err)
	}
	if code != http.StatusOK {
		return "", c.unexpected("version", code)
	}
	var v struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(b, &v); err != nil || v.Version == "" {
		return "", unreachable("the worker's root answer has no version", "check that --connect-url is a Kafka Connect worker")
	}
	return v.Version, nil
}

// Task is one task of a connector.
type Task struct {
	ID    int    `json:"id"`
	State string `json:"state"`
}

// Status is GET /connectors/<name>/status.
type Status struct {
	State string
	Tasks []Task
}

// Status returns the connector's status. A connector the worker does not know
// is (Status{}, false, nil).
func (c *Client) Status(ctx context.Context, name string) (Status, bool, error) {
	code, b, err := c.do(ctx, http.MethodGet, name, "/status")
	if err != nil {
		return Status{}, false, c.fail("status", err)
	}
	switch code {
	case http.StatusOK:
	case http.StatusNotFound:
		return Status{}, false, nil
	default:
		return Status{}, false, c.unexpected("status", code)
	}
	var s struct {
		Connector struct {
			State string `json:"state"`
		} `json:"connector"`
		Tasks []Task `json:"tasks"`
	}
	if err := json.Unmarshal(b, &s); err != nil || s.Connector.State == "" {
		return Status{}, false, unreachable("the connector's status has a shape this command does not read", "check that --connect-url is a Kafka Connect worker")
	}
	return Status{State: s.Connector.State, Tasks: s.Tasks}, true, nil
}

// Config returns the connector's config as the worker holds it. Secrets are
// returned in clear by Kafka Connect 4.0.0, so the caller redacts before it
// stores or prints any of it.
func (c *Client) Config(ctx context.Context, name string) (map[string]string, error) {
	code, b, err := c.do(ctx, http.MethodGet, name, "/config")
	if err != nil {
		return nil, c.fail("config", err)
	}
	if code != http.StatusOK {
		return nil, c.unexpected("config", code)
	}
	var m map[string]string
	dec := json.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(&m); err != nil {
		return nil, unreachable("the connector's config has a shape this command does not read", "check that --connect-url is a Kafka Connect worker")
	}
	return m, nil
}

// Stop sends PUT /connectors/<name>/stop (Kafka 3.5+). It does not wait: the
// call returns 204 before the task has stopped. A missing connector is an
// error here (it was there a moment ago).
func (c *Client) Stop(ctx context.Context, name string) error {
	code, _, err := c.do(ctx, http.MethodPut, name, "/stop")
	if err != nil {
		return c.fail("stop", err)
	}
	switch code {
	case http.StatusNoContent, http.StatusAccepted, http.StatusOK:
		return nil
	case http.StatusNotFound:
		return unreachable(fmt.Sprintf("Kafka Connect has no connector %q to stop", name), "check the connector name")
	default:
		return c.unexpected("stop", code)
	}
}

// Delete sends DELETE /connectors/<name>. A connector that is already gone
// counts as deleted. The cutover never deletes a connector: a worker that
// cannot stop one with PUT /stop is refused. Tests use it to clean up.
func (c *Client) Delete(ctx context.Context, name string) error {
	code, _, err := c.do(ctx, http.MethodDelete, name, "")
	if err != nil {
		return c.fail("delete", err)
	}
	switch code {
	case http.StatusNoContent, http.StatusOK, http.StatusNotFound:
		return nil
	default:
		return c.unexpected("delete", code)
	}
}

// WaitStopped polls every interval until a poll sees the connector STOPPED
// with no task, and returns nil then. Any other state is waited through
// until the timeout, which is migrate.kafka_connect.stop_timeout. It sees
// only what its polls see and does not look at Postgres; the cutover's
// handoff has a wait of its own that also requires Debezium's slot to be
// released. Tests and operator helpers use it.
func (c *Client) WaitStopped(ctx context.Context, name string, timeout, every time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		st, found, err := c.Status(ctx, name)
		switch {
		case err != nil && ctx.Err() == nil:
			return err
		case err == nil && found && st.State == stateStopped && len(st.Tasks) == 0:
			return nil
		}
		select {
		case <-ctx.Done():
			ce := conduiterr.New(kcmigrate.CodeStopTimeout, fmt.Sprintf("Kafka Connect did not finish stopping %q within %s (state %s, %d tasks)", name, timeout, st.State, len(st.Tasks)))
			ce.Suggestion = "Debezium may still be writing. Check the worker's log, stop the connector (PUT /connectors/<name>/stop), then try again"
			return ce
		case <-time.After(every):
		}
	}
}

// Validate sends PUT /connector-plugins/<class>/config/validate with cfg and
// returns the errors the worker reports, by config key. It creates and
// changes nothing. The worker runs the plugin's own validation as well as
// its client override policy (AbstractHerder.validateConnectorConfig), so a
// key the policy rejects comes back with the policy named, for example "The
// 'None' policy does not allow 'acks' to be overridden in the connector
// configuration." (Kafka Connect 4.0.0).
func (c *Client) Validate(ctx context.Context, class string, cfg map[string]string) (map[string][]string, error) {
	if class == "" || strings.ContainsAny(class, "/\\") || strings.Contains(class, "..") {
		return nil, unreachable(fmt.Sprintf("the connector class %q cannot be validated", class), "check the connector's connector.class")
	}
	body, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	ref := *c.base
	ref.Path = c.base.Path + "/connector-plugins/" + class + "/config/validate"
	ref.RawPath = c.base.EscapedPath() + "/connector-plugins/" + url.PathEscape(class) + "/config/validate"
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, ref.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, c.fail("validate", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, MaxBytes+1))
	if err != nil {
		return nil, c.fail("validate", err)
	}
	if len(b) > MaxBytes {
		return nil, cerrors.New("response larger than 8 MiB")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, c.unexpected("validate", resp.StatusCode)
	}
	var v struct {
		Configs []struct {
			Value struct {
				Name   string   `json:"name"`
				Errors []string `json:"errors"`
			} `json:"value"`
		} `json:"configs"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, unreachable("the worker's validation answer has a shape this command does not read", "check that --connect-url is a Kafka Connect worker")
	}
	out := map[string][]string{}
	for _, ci := range v.Configs {
		if len(ci.Value.Errors) > 0 {
			out[ci.Value.Name] = ci.Value.Errors
		}
	}
	return out, nil
}
