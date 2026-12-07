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

import "strings"

// kafkaClientConfigs are standard Kafka producer, consumer and admin client
// config names, by exact name, from the Apache Kafka client documentation.
// They let a producer.override.<name>, consumer.override.<name> or
// admin.override.<name> key be shown by its real name, which the KIP-1188
// findings and the allowlist they suggest need, without printing a name that
// came from the input: a name outside this list is "<unknown key #n>". A name
// missing here only costs a placeholder.
var kafkaClientConfigs = toSet(
	// Common to all clients.
	"bootstrap.servers", "client.id", "client.dns.lookup", "metadata.max.age.ms", "send.buffer.bytes", "receive.buffer.bytes",
	"reconnect.backoff.ms", "reconnect.backoff.max.ms", "retries", "retry.backoff.ms", "retry.backoff.max.ms", "request.timeout.ms",
	"connections.max.idle.ms", "metric.reporters", "metrics.num.samples", "metrics.sample.window.ms", "metrics.recording.level",
	"security.protocol", "security.providers", "socket.connection.setup.timeout.ms", "socket.connection.setup.timeout.max.ms",
	"sasl.mechanism", "sasl.jaas.config", "sasl.client.callback.handler.class", "sasl.login.callback.handler.class",
	"sasl.login.class", "sasl.kerberos.service.name", "sasl.kerberos.kinit.cmd", "sasl.kerberos.min.time.before.relogin",
	"sasl.kerberos.ticket.renew.jitter", "sasl.kerberos.ticket.renew.window.factor", "sasl.login.refresh.buffer.seconds",
	"sasl.login.refresh.min.period.seconds", "sasl.login.refresh.window.factor", "sasl.login.refresh.window.jitter",
	"sasl.login.connect.timeout.ms", "sasl.login.read.timeout.ms", "sasl.login.retry.backoff.ms", "sasl.login.retry.backoff.max.ms",
	"sasl.oauthbearer.token.endpoint.url", "sasl.oauthbearer.scope.claim.name", "sasl.oauthbearer.sub.claim.name",
	"sasl.oauthbearer.jwks.endpoint.url", "sasl.oauthbearer.clock.skew.seconds", "sasl.oauthbearer.expected.audience",
	"sasl.oauthbearer.expected.issuer", "sasl.oauthbearer.jwks.endpoint.refresh.ms",
	"ssl.protocol", "ssl.provider", "ssl.cipher.suites", "ssl.enabled.protocols", "ssl.keystore.type", "ssl.keystore.location",
	"ssl.keystore.password", "ssl.keystore.key", "ssl.keystore.certificate.chain", "ssl.key.password", "ssl.truststore.type",
	"ssl.truststore.location", "ssl.truststore.password", "ssl.truststore.certificates", "ssl.keymanager.algorithm",
	"ssl.trustmanager.algorithm", "ssl.endpoint.identification.algorithm", "ssl.secure.random.implementation",
	"ssl.engine.factory.class", "interceptor.classes", "enable.metrics.push", "client.rack",
	// Producer.
	"acks", "batch.size", "buffer.memory", "compression.type", "compression.gzip.level", "compression.lz4.level",
	"compression.zstd.level", "delivery.timeout.ms", "enable.idempotence", "linger.ms", "max.block.ms", "max.in.flight.requests.per.connection",
	"max.request.size", "partitioner.class", "partitioner.adaptive.partitioning.enable", "partitioner.availability.timeout.ms",
	"partitioner.ignore.keys", "transaction.timeout.ms", "transactional.id", "key.serializer", "value.serializer",
	"transaction.two.phase.commit.enable",
	// Consumer.
	"group.id", "group.instance.id", "group.protocol", "group.remote.assignor", "session.timeout.ms", "heartbeat.interval.ms",
	"enable.auto.commit", "auto.commit.interval.ms", "auto.offset.reset", "fetch.min.bytes", "fetch.max.bytes", "fetch.max.wait.ms",
	"max.partition.fetch.bytes", "max.poll.interval.ms", "max.poll.records", "isolation.level", "partition.assignment.strategy",
	"check.crcs", "default.api.timeout.ms", "exclude.internal.topics", "allow.auto.create.topics", "key.deserializer", "value.deserializer",
	// Admin.
	"retries.backoff.ms",
)

func toSet(vals ...string) map[string]bool {
	m := make(map[string]bool, len(vals))
	for _, v := range vals {
		m[v] = true
	}
	return m
}

// printableKey reports whether the key is, by exact name, a key the rule
// data knows (exact decides that, from the engine) or an override of a
// standard Kafka client config.
func printableKey(exact func(string) bool, key string) bool {
	if exact(key) {
		return true
	}
	if n, ok := overrideOf(key); ok {
		return kafkaClientConfigs[n]
	}
	return false
}

// knownClientConfig reports whether n, the name after an override prefix, is a
// standard Kafka client config.
func knownClientConfig(n string) bool { return kafkaClientConfigs[strings.TrimSpace(n)] }

// PrintableKey reports whether key may be printed for a connector: exact is
// the rule-data lookup (rules.Engine.ExactKey for its class), and an override
// of a standard Kafka client config also counts. It is the only test `kc diff`
// and `kc lint` apply to a key name from the input.
func PrintableKey(exact func(key string) bool, key string) bool { return printableKey(exact, key) }
