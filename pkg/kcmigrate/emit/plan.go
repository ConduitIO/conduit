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

// Package emit turns classified Kafka Connect keys into a Conduit pipeline:
// version 2.2 YAML that `conduit pipelines validate` accepts. Rule data names
// an emit kind per key; the kinds are the code in this package.
//
// Invariants:
//   - A setting is written by at most one key. A second key that maps onto
//     the same setting turns into a blocking kc.key_conflict entry instead
//     of silently overwriting the first.
//   - A secret value never reaches a pipeline file: it is replaced by a
//     ${VAR} reference and listed, without its value, in
//     secrets.env.template.
//   - Output is deterministic: settings are written in sorted order.
package emit

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/yaml/v3"
)

// Sides of a pipeline.
const (
	SideSource      = "source"
	SideDestination = "destination"
)

// Plan is one generated pipeline under construction.
type Plan struct {
	// ID is the pipeline id, the connector name.
	ID string
	// File is the pipeline file path relative to the output directory.
	File       string
	connectors []connectorDef
	dlq        *dlqDef
	stopped    bool              // a key requires the pipeline stopped
	scope      string            // rules.ScopeSource or rules.ScopeSink: which client Kafka Connect runs
	owner      map[string]owner  // config path -> origin, key and layer that set it
	superseded map[keyRef]string // origin and key -> the higher-layer key that replaced its value
	origin     string            // origin of the action being applied
	layer      int               // layer of the action being applied
	config     map[string]string // the connector's values, for finishers
	pgURL      map[string]string // Postgres connection URL parts, assembled by the pg-url finisher
	mysql      *mysqlState       // what the MySQL kinds recorded, for the mysql-pipeline finisher
	jdbc       *jdbcState        // what the JDBC source kinds recorded, for the jdbc-source-pipeline finisher
	sinkConn   *sinkState        // what the JDBC sink kinds recorded, for the jdbc-sink finisher
	// literalSecret: a kind saw a literal secret inside a value that is not a
	// secret key (a password in a JDBC URL), see SawLiteralSecret.
	literalSecret bool
	// altDest: the destination plugins a file may choose between, when it emits several.
	altDest []string
	// dialectPlugins maps a JDBC dialect to the source plugin a class with
	// several sources emits; SetConfig picks one from connection.url.
	dialectPlugins map[string]string
	secrets        []Secret
	ownRefs        map[string]bool // variables migrate wrote before their Secret was recorded
	envs           *EnvNames
	sinkBlocked    map[string]bool   // worker keys the block-sinks kind blocked on this pipeline
	protocol       map[keyRef]string // upper-cased security.protocol value each tls-from-protocol key wrote
}

// Secret is an environment variable a pipeline references instead of a
// secret value. It never holds the value.
type Secret struct {
	Env       string
	Connector string
	Key       string
	Origin    string
	// Reference is the config-provider reference the value was, if any, so
	// the operator knows where the value lives.
	Reference string
	// Literal means the input held the secret itself, not a reference.
	Literal bool
}

type pipelineFile struct {
	Version   string        `yaml:"version"`
	Pipelines []pipelineDef `yaml:"pipelines"`
}

type pipelineDef struct {
	ID          string         `yaml:"id"`
	Status      string         `yaml:"status"`
	Description string         `yaml:"description,omitempty"`
	Connectors  []connectorDef `yaml:"connectors"`
	DLQ         *dlqDef        `yaml:"dead-letter-queue,omitempty"`
}

type dlqDef struct {
	WindowSize          int `yaml:"window-size"`
	WindowNackThreshold int `yaml:"window-nack-threshold"`
}

type connectorDef struct {
	ID         string            `yaml:"id"`
	Type       string            `yaml:"type"`
	Plugin     string            `yaml:"plugin"`
	Settings   map[string]string `yaml:"settings,omitempty"`
	Processors []ProcessorDef    `yaml:"processors,omitempty"`
}

// ProcessorDef is a connector processor of the generated pipeline.
type ProcessorDef struct {
	ID        string            `yaml:"id"`
	Plugin    string            `yaml:"plugin"`
	Condition string            `yaml:"condition,omitempty"`
	Settings  map[string]string `yaml:"settings,omitempty"`
}

// AppendProcessor appends a processor to the connector of side (source or
// destination) and returns its JSON pointer. Processors keep the order they
// are appended in, which for SMTs is transforms= order. Converter rules
// that emit a decode processor (sink) or an encode processor (source) must
// place it before or after the SMT processors respectively, as Kafka Connect
// runs the converter after a source's transforms and before a sink's; no
// converter rule emits a processor yet.
func (p *Plan) AppendProcessor(side string, def ProcessorDef) (string, error) {
	if side != SideSource && side != SideDestination {
		return "", cerrors.Errorf("processors go on the source or destination connector, not %q", side)
	}
	idx, err := p.sides(side)
	if err != nil {
		return "", err
	}
	c := &p.connectors[idx[0]]
	for _, q := range c.Processors {
		if q.ID == def.ID {
			return "", cerrors.Errorf("processor id %q is already used on the %s connector", def.ID, side)
		}
	}
	if len(def.Settings) > 0 {
		escaped := make(map[string]string, len(def.Settings))
		for k, v := range def.Settings {
			escaped[k] = p.escapeDollar(v)
		}
		def.Settings = escaped
	}
	c.Processors = append(c.Processors, def)
	return fmt.Sprintf("/pipelines/0/connectors/%d/processors/%d", idx[0], len(c.Processors)-1), nil
}

// Processors returns the JSON pointer of side's processors list and the
// number of processors on it.
func (p *Plan) Processors(side string) (string, int, error) {
	idx, err := p.sides(side)
	if err != nil {
		return "", 0, err
	}
	return fmt.Sprintf("/pipelines/0/connectors/%d/processors", idx[0]), len(p.connectors[idx[0]].Processors), nil
}

// Setting returns the value of a setting of side's first connector.
func (p *Plan) Setting(side, name string) (string, bool) {
	idx, err := p.sides(side)
	if err != nil {
		return "", false
	}
	v, ok := p.connectors[idx[0]].Settings[name]
	return v, ok
}

// Scope is the class's Kafka Connect connector type, rules.ScopeSource or
// rules.ScopeSink.
func (p *Plan) Scope() string { return p.scope }

// layerTransforms is above every key layer: a transform chain runs after
// the connector's own configuration, so the topic it ends with replaces the
// one the connector rules wrote.
const layerTransforms = 90

// SetTransformedTopic writes the topic a translated transform chain ends
// with to setting name of side, above every key's layer, and returns its
// JSON pointer. The key that wrote the topic before keeps its entry, which
// the run marks overridden.
func (p *Plan) SetTransformedTopic(side, name, value string) (string, error) {
	p.origin, p.layer = OriginConnector, layerTransforms
	path, _, err := p.Set(side, name, value, "transforms")
	if err != nil {
		return "", cerrors.Errorf("write the transformed topic: %w", err)
	}
	return path, nil
}

var fileUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// EnvNames hands out the secret variables of one migration run. It is
// shared by every plan of the run, so two connectors whose names sanitize
// alike (my-conn and my_conn) never share a variable and run with each
// other's secret.
type EnvNames struct {
	owner map[string]string // variable -> connector and key it stands for
}

// NewEnvNames returns an empty registry.
func NewEnvNames() *EnvNames { return &EnvNames{owner: map[string]string{}} }

// envReferenceOwner owns the names that ${env:NAME} references use.
const envReferenceOwner = "\x00env"

// Reserve marks name as used by a ${env:NAME} reference in the run, so no
// generated variable takes it: the operator fills that variable for the
// reference, with another value.
func (n *EnvNames) Reserve(name string) { n.owner[name] = envReferenceOwner }

// ReserveReferences reserves the variable of every value that is exactly a
// ${env:NAME} reference.
func (n *EnvNames) ReserveReferences(values []string) {
	for _, v := range values {
		if m := envReference.FindStringSubmatch(strings.TrimSpace(v)); m != nil {
			n.Reserve(m[1])
		}
	}
}

// claim returns name, or name_2, name_3, ... if another owner has it.
func (n *EnvNames) claim(name, owner string) string {
	candidate := name
	for i := 2; ; i++ {
		if o, ok := n.owner[candidate]; !ok || o == owner {
			n.owner[candidate] = owner
			return candidate
		}
		candidate = fmt.Sprintf("%s_%d", name, i)
	}
}

// NewPlan starts a pipeline for connector name with the plugins the class's
// rule file emits: one source and one destination. scope is the class's
// Kafka Connect connector type, rules.ScopeSource or rules.ScopeSink; it
// decides which pipeline connector Kafka Connect's own Kafka client becomes.
// envs is the run's variable registry.
func NewPlan(name, scope string, emits []rules.Emit, envs *EnvNames) (*Plan, error) {
	if scope != rules.ScopeSource && scope != rules.ScopeSink {
		return nil, cerrors.Errorf("scope %q is not a connector type", scope)
	}
	p := &Plan{
		ID: name, File: "pipelines/" + fileUnsafe.ReplaceAllString(name, "_") + ".yaml", scope: scope,
		owner: map[string]owner{}, superseded: map[keyRef]string{}, protocol: map[keyRef]string{}, origin: OriginConnector, envs: envs,
	}
	for _, side := range []string{SideSource, SideDestination} {
		var plugin string
		for _, e := range emits {
			if e.Role != side {
				continue
			}
			if e.Dialect != "" {
				// A class whose source depends on the database its config
				// names. The first listed is the default until SetConfig
				// reads connection.url.
				if p.dialectPlugins == nil {
					p.dialectPlugins = map[string]string{}
				}
				p.dialectPlugins[e.Dialect] = e.Plugin
				if plugin == "" {
					plugin = e.Plugin
				}
				continue
			}
			if plugin != "" {
				// Only a destination may be chosen between (the JDBC
				// sink's postgres and mysql, by the scheme of
				// connection.url); the first one emitted is the default,
				// and a kind switches it with useDestination.
				if side != SideDestination {
					return nil, cerrors.Errorf("rule file emits two %s plugins", side)
				}
				p.altDest = append(p.altDest, e.Plugin)
				continue
			}
			plugin = e.Plugin
			if side == SideDestination {
				p.altDest = []string{e.Plugin}
			}
		}
		if plugin == "" {
			return nil, cerrors.Errorf("rule file emits no %s plugin", side)
		}
		p.connectors = append(p.connectors, connectorDef{ID: side, Type: side, Plugin: plugin})
	}
	return p, nil
}

// SawLiteralSecret reports whether a kind found a literal secret inside the
// value of a key whose name does not mark it secret (a password in the query
// of connection.url). The input file itself holds it, so the run adds the
// kc.secret_plaintext note.
func (p *Plan) SawLiteralSecret() bool { return p.literalSecret }

// useDestination switches the destination to plugin, one of the plugins the
// rule file emits for it. A plugin the file does not emit is a bug in the rule
// data or the kind.
func (p *Plan) useDestination(plugin string) error {
	if !slices.Contains(p.altDest, plugin) {
		return cerrors.Errorf("rule file does not emit %s as the destination", plugin)
	}
	p.connector(SideDestination).Plugin = plugin
	return nil
}

// Plugin returns the plugin of side.
func (p *Plan) Plugin(side string) string {
	if c := p.connector(side); c != nil {
		return c.Plugin
	}
	return ""
}

func (p *Plan) connector(side string) *connectorDef {
	for i := range p.connectors {
		if p.connectors[i].Type == side {
			return &p.connectors[i]
		}
	}
	return nil
}

// ConflictError is returned by Set when a setting already has another owner.
type ConflictError struct {
	Setting, Owner string
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("setting %s is already set by %s", e.Setting, e.Owner)
}

// Kafka-facing sides: Kafka Connect's own client of a connector, a producer
// for a source connector and a consumer for a sink. In the pipeline it is
// the builtin:kafka destination of a source, or the builtin:kafka source of
// a sink. Shared and worker rules name these instead of source or
// destination. A pipeline may have a second Kafka connector (MirrorMaker's
// source is its own consumer of another cluster); no shared or worker key
// reaches that one, as no worker key reaches MirrorMaker's consumer.
const (
	SideKafka    = "kafka"    // Kafka Connect's client, producer or consumer
	SideProducer = "producer" // Kafka Connect's client, if it is a producer
	SideConsumer = "consumer" // Kafka Connect's client, if it is a consumer
)

const kafkaPlugin = "builtin:kafka"

// ErrNoSide is returned by Set when the pipeline has no connector on the
// named side, for example a producer setting on a sink's pipeline.
var ErrNoSide = cerrors.New("the pipeline has no connector on this side")

// connectSide is the pipeline side Kafka Connect's own client becomes: the
// destination of a source connector, the source of a sink.
func (p *Plan) connectSide() string {
	if p.scope == rules.ScopeSink {
		return SideSource
	}
	return SideDestination
}

// sides resolves a side name to connector indexes.
func (p *Plan) sides(side string) ([]int, error) {
	var want string
	switch side {
	case SideSource, SideDestination:
		want = side
	case SideKafka:
		want = p.connectSide()
	case SideProducer:
		if p.scope == rules.ScopeSource {
			want = SideDestination
		}
	case SideConsumer:
		if p.scope == rules.ScopeSink {
			want = SideSource
		}
	default:
		return nil, cerrors.Errorf("unknown side %q", side)
	}
	kafkaOnly := side != SideSource && side != SideDestination
	var out []int
	for i, c := range p.connectors {
		if want != "" && c.Type == want && (!kafkaOnly || c.Plugin == kafkaPlugin) {
			out = append(out, i)
		}
	}
	if len(out) == 0 {
		return nil, ErrNoSide
	}
	return out, nil
}

// Origins of a key: the worker file or the connector config. A worker key
// and a connector key of the same name (producer.sasl.mechanism, say) are
// different keys.
const (
	OriginWorker    = "worker"
	OriginConnector = "connector"
)

// keyRef names a key with its origin.
type keyRef struct{ origin, key string }

// owner records which key wrote a setting, and at which layer.
type owner struct {
	keyRef
	layer int
}

// Layers order the sources Kafka Connect merges into one client or
// connector config, lowest first (Worker.baseProducerConfigs and
// baseConsumerConfigs, Apache Kafka 4.2.0, Worker.java:837-874 and 911-942):
// worker keys, then the worker's producer./consumer.-prefixed keys, then the
// connector's own keys, then its producer.override./consumer.override. keys.
// A rule's emit action picks its place within its file's base with a named
// layer (see layerOffsets); LayerFallback is below every other layer and is
// used as a whole or not at all (ApplyAll).
const (
	LayerFallback  = 5
	LayerWorker    = 10
	LayerConnector = 30
)

// Set writes setting on every connector of side for key, at the layer of the
// action being applied, and returns the JSON pointer to the first. A higher
// layer replaces a lower one, as in Kafka Connect, and the replaced key is
// recorded (Superseded). If a higher layer already set it, nothing is
// written and overriddenBy names that key. Two keys at the same layer fail
// with *ConflictError. ErrNoSide when the side does not exist in this
// pipeline; an error for an unknown side.
func (p *Plan) Set(side, setting, value, key string) (path, overriddenBy string, err error) {
	return p.put(side, setting, &value, key)
}

// claim takes setting for key, like Set, but leaves it unset: the key is
// blocked, and its value, which Kafka Connect would use, cannot be written.
// A lower layer's value is removed and a later lower layer cannot fill it.
func (p *Plan) claim(side, setting, key string) {
	if _, _, err := p.put(side, setting, nil, key); err != nil {
		return // a conflict or a missing side leaves nothing to claim
	}
}

// put writes value, or removes the setting when value is nil.
func (p *Plan) put(side, setting string, value *string, key string) (path, overriddenBy string, err error) {
	idx, err := p.sides(side)
	if err != nil {
		return "", "", err
	}
	// Each connector of the side is decided on its own: a worker
	// bootstrap.servers for every Kafka connector may lose on the source
	// (a connector key set it) and win on the destination.
	var write []int
	var paths []string
	for _, i := range idx {
		path := fmt.Sprintf("/pipelines/0/connectors/%d/settings/%s", i, escapePointer(setting))
		o, ok := p.owner[path]
		me := keyRef{origin: p.origin, key: key}
		switch {
		// The same key may write a setting again at its own layer (a kind
		// that writes one setting on two connectors); a key of the same
		// name from another origin is another key, decided by layer.
		case !ok || o.layer < p.layer || (o.layer == p.layer && o.keyRef == me):
			write = append(write, i)
			paths = append(paths, path)
		case o.layer > p.layer:
			overriddenBy = o.key
		default:
			return "", "", &ConflictError{Setting: setting, Owner: o.key}
		}
	}
	if len(write) == 0 {
		return fmt.Sprintf("/pipelines/0/connectors/%d/settings/%s", idx[0], escapePointer(setting)), overriddenBy, nil
	}
	me := keyRef{origin: p.origin, key: key}
	if value != nil {
		v := p.escapeDollar(*value)
		value = &v
	}
	for j, i := range write {
		if o, ok := p.owner[paths[j]]; ok && o.keyRef != me {
			p.superseded[o.keyRef] = key
		}
		c := &p.connectors[i]
		switch {
		case value == nil:
			delete(c.Settings, setting)
		case c.Settings == nil:
			c.Settings = map[string]string{setting: *value}
		default:
			c.Settings[setting] = *value
		}
		p.owner[paths[j]] = owner{keyRef: me, layer: p.layer}
	}
	return paths[0], "", nil
}

// supersededBy returns the key that replaced the value key of origin wrote,
// if a higher layer replaced it.
func (p *Plan) supersededBy(origin, key string) (string, bool) {
	by, ok := p.superseded[keyRef{origin: origin, key: key}]
	return by, ok
}

// SinkBlocked reports whether the worker key was made blocking on this
// pipeline by the block-sinks kind.
func (p *Plan) SinkBlocked(key string) bool { return p.sinkBlocked[key] }

// HasSinkBlocked reports whether block-sinks blocked any worker key on this
// pipeline.
func (p *Plan) HasSinkBlocked() bool { return len(p.sinkBlocked) > 0 }

// Stopped reports whether a key requires the pipeline written stopped,
// regardless of --accept-gaps.
func (p *Plan) Stopped() bool { return p.stopped }

// Secrets returns the environment variables the pipeline references. A
// variable whose setting a higher layer replaced is left out: the operator
// would be asked to fill a variable nothing reads.
func (p *Plan) Secrets() []Secret {
	var out []Secret
	for _, s := range p.secrets {
		if p.references("${" + s.Env + "}") {
			out = append(out, s)
		}
	}
	return out
}

func (p *Plan) references(ref string) bool {
	for _, c := range p.connectors {
		for _, v := range c.Settings {
			if strings.Contains(v, ref) {
				return true
			}
		}
	}
	return false
}

// YAML renders the pipeline file.
func (p *Plan) YAML(status, description string) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	err := enc.Encode(pipelineFile{
		Version: "2.2",
		Pipelines: []pipelineDef{{
			ID: p.ID, Status: status, Description: description, Connectors: p.connectors, DLQ: p.dlq,
		}},
	})
	if err == nil {
		err = enc.Close()
	}
	if err != nil {
		return nil, cerrors.Errorf("encode pipeline %s: %w", p.ID, err)
	}
	return buf.Bytes(), nil
}

func escapePointer(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

// HaltOnFailure writes a dead-letter queue that stops the pipeline on the
// first failed record (window 1, threshold 0), Kafka Connect's
// errors.tolerance=none. It is Conduit's default too; writing it explicitly
// keeps the behavior if the default ever changes.
func (p *Plan) HaltOnFailure() string {
	p.dlq = &dlqDef{WindowSize: 1, WindowNackThreshold: 0}
	return "/pipelines/0/dead-letter-queue"
}

// escapeDollar makes v a setting value Conduit resolves back to v. Conduit
// expands ${NAME} and $NAME in every connector and processor setting when the
// pipeline starts (env.ResolveEnv, called by the engine's settings resolver and
// by runnable processors), and reads "$$" as a literal "$"
// (pkg/foundation/env/env.go, "$$ is a literal $"). A Kafka Connect value with a
// "$" is a literal, so each "$" becomes "$$": without it pa$word is read as a
// reference to the variable word, ${HOME} is replaced by the Conduit
// process's HOME, and a ${AWS_SECRET_ACCESS_KEY} in a topic name would pull an
// unrelated secret into a setting (invariant 6: a value is never silently
// changed). The only "$" left alone starts a ${NAME} that migrate itself wrote
// for this pipeline: a variable of p.secrets, or one marked with allowRef.
func (p *Plan) escapeDollar(v string) string {
	if !strings.Contains(v, "$") {
		return v
	}
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] == '$' {
			if name, n, ok := leadingRef(v[i:]); ok && p.isOwnRef(name) {
				b.WriteString(v[i : i+n])
				i += n - 1
				continue
			}
			b.WriteString("$$")
			continue
		}
		b.WriteByte(v[i])
	}
	return b.String()
}

// leadingRef parses "${NAME}" at the start of s and returns NAME and the length
// of the reference.
func leadingRef(s string) (name string, n int, ok bool) {
	if !strings.HasPrefix(s, "${") {
		return "", 0, false
	}
	end := strings.IndexByte(s, '}')
	if end < 0 {
		return "", 0, false
	}
	name = s[2:end]
	if !envName.MatchString(name) {
		return "", 0, false
	}
	return name, end + 1, true
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// allowRef marks env as a variable migrate wrote into this pipeline, before
// its Secret is recorded.
func (p *Plan) allowRef(env string) {
	if p.ownRefs == nil {
		p.ownRefs = map[string]bool{}
	}
	p.ownRefs[env] = true
}

func (p *Plan) isOwnRef(name string) bool {
	if p.ownRefs[name] {
		return true
	}
	for _, s := range p.secrets {
		if s.Env == name {
			return true
		}
	}
	return false
}
