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

package kcrest

import (
	"net/http"
	"strconv"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	promclient "github.com/prometheus/client_golang/prometheus"
)

const (
	labelRoute = "route"
	labelOther = "other"
)

// metrics are the listener's request metrics, on the engine's registry.
type metrics struct {
	requests *promclient.CounterVec
	seconds  *promclient.HistogramVec
	// blocked and literal count requests refused because the translation was
	// blocked or held a plain secret.
	blocked *promclient.CounterVec
	literal promclient.Counter
	// deleteRefused counts DELETE requests refused because they would
	// discard offsets.
	deleteRefused promclient.Counter
}

func newMetrics(reg promclient.Registerer) *metrics {
	m := &metrics{
		requests: promclient.NewCounterVec(promclient.CounterOpts{
			Name: "conduit_kcrest_requests_total",
			Help: "Requests served by the Kafka Connect REST listener, by route, method and status code.",
		}, []string{labelRoute, "method", "code"}),
		seconds: promclient.NewHistogramVec(promclient.HistogramOpts{
			Name:    "conduit_kcrest_request_seconds",
			Help:    "Duration of requests served by the Kafka Connect REST listener, by route.",
			Buckets: promclient.DefBuckets,
		}, []string{labelRoute}),
		blocked: promclient.NewCounterVec(promclient.CounterOpts{
			Name: "conduit_kcrest_translation_blocked_total",
			Help: "Create or update requests refused because the translation had a blocking finding, by connector class and code.",
		}, []string{"class", "code"}),
		deleteRefused: promclient.NewCounter(promclient.CounterOpts{
			Name: "conduit_kcrest_delete_refused_total",
			Help: "DELETE requests refused because the connector's pipeline holds a position that deleting would discard (kc.rest.delete_discards_offsets). A rising count with no operator action means a client keeps trying to delete a connector it cannot.",
		}),
		literal: promclient.NewCounter(promclient.CounterOpts{
			Name: "conduit_kcrest_literal_secret_refused_total",
			Help: "Create or update requests refused because a secret key held a plain value.",
		}),
	}
	if reg == nil {
		return m
	}
	// Several runtimes in one process share a registry; reuse the collector
	// that is already there instead of failing or panicking.
	if err := reg.Register(m.requests); err != nil {
		var are promclient.AlreadyRegisteredError
		if cerrors.As(err, &are) {
			if existing, ok := are.ExistingCollector.(*promclient.CounterVec); ok {
				m.requests = existing
			}
		}
	}
	if err := reg.Register(m.blocked); err != nil {
		var are promclient.AlreadyRegisteredError
		if cerrors.As(err, &are) {
			if existing, ok := are.ExistingCollector.(*promclient.CounterVec); ok {
				m.blocked = existing
			}
		}
	}
	if err := reg.Register(m.deleteRefused); err != nil {
		var are promclient.AlreadyRegisteredError
		if cerrors.As(err, &are) {
			if existing, ok := are.ExistingCollector.(promclient.Counter); ok {
				m.deleteRefused = existing
			}
		}
	}
	if err := reg.Register(m.literal); err != nil {
		var are promclient.AlreadyRegisteredError
		if cerrors.As(err, &are) {
			if existing, ok := are.ExistingCollector.(promclient.Counter); ok {
				m.literal = existing
			}
		}
	}
	if err := reg.Register(m.seconds); err != nil {
		var are promclient.AlreadyRegisteredError
		if cerrors.As(err, &are) {
			if existing, ok := are.ExistingCollector.(*promclient.HistogramVec); ok {
				m.seconds = existing
			}
		}
	}
	return m
}

// observe records one finished request. The route is the matched pattern, so
// the label set is bounded by the routes and never by connector names.
func (m *metrics) observe(r *http.Request, code int, d time.Duration) {
	route := r.Pattern
	if route == "" {
		route = "unmatched"
	}
	method := r.Method
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
	default:
		method = labelOther // keeps the label set bounded against arbitrary method tokens
	}
	m.requests.WithLabelValues(route, method, strconv.Itoa(code)).Inc()
	m.seconds.WithLabelValues(route).Observe(d.Seconds())
}

// refused counts a refused translation. The class label is bounded: a class
// that is not one the rules know is "unknown", never client text.
func (m *metrics) refused(code, class string) {
	if code == CodeLiteralSecret.Reason() {
		m.literal.Inc()
		return
	}
	m.blocked.WithLabelValues(class, code).Inc()
}

// softDeleted registers the gauge of soft-deleted connectors. Their pipelines
// still hold their sources' resources (a Postgres replication slot retains
// WAL), so the count must be visible; it is read from the store on each
// scrape.
func (m *metrics) softDeleted(reg promclient.Registerer, count func() float64) {
	if reg == nil {
		return
	}
	g := promclient.NewGaugeFunc(promclient.GaugeOpts{
		Name: "conduit_kcrest_soft_deleted_connectors",
		Help: "Connectors deleted through the Kafka Connect REST API in soft mode, whose pipelines and positions are kept and whose sources' resources (a Postgres replication slot, a consumer group seat) stay held. List them at GET /conduit/connectors?state=deleted.",
	}, count)
	if err := reg.Register(g); err != nil {
		var are promclient.AlreadyRegisteredError
		_ = cerrors.As(err, &are) // several runtimes in one process: the first registration stays
	}
}
