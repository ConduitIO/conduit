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

package emit

import (
	"os"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/matryer/is"
)

// TestActions_RuleData checks every emit action of the embedded rule data
// and of the test rules against the registered kinds.
func TestActions_RuleData(t *testing.T) {
	is := is.New(t)
	builtin, err := rules.Builtin()
	is.NoErr(err)
	is.NoErr(CheckActions(builtin.Actions()))
	test, err := rules.Load(os.DirFS("../rules/testdata/valid"))
	is.NoErr(err)
	is.True(len(test.Actions()) > 0)
	is.NoErr(CheckActions(test.Actions()))
}

func TestCheckActions_Rejects(t *testing.T) {
	is := is.New(t)
	err := CheckActions([]rules.ActionRef{
		{File: "f", Key: "a", Action: rules.Action{Kind: "nope"}},
		{File: "f", Key: "b", Action: rules.Action{Kind: "setting", Args: map[string]string{"name": "x"}}},
		{File: "f", Key: "c", Action: rules.Action{Kind: "setting", Args: map[string]string{"side": "source"}}},
	})
	is.True(err != nil)
	for _, want := range []string{"unknown emit kind", "needs side", "needs a name"} {
		is.True(strings.Contains(err.Error(), want))
	}
}

func TestIsSecretKey(t *testing.T) {
	is := is.New(t)
	secret := []string{
		"database.password", "connection.password", "aws.secret.access.key", "sasl.jaas.config",
		"basic.auth.user.info", "s3.sse.customer.key", "auth.token", "x.credentials", "Some.PASSWORD",
	}
	for _, k := range secret {
		is.True(kcmigrate.IsSecretKey(k))
	}
	for _, k := range []string{"key.converter", "message.key.columns", "database.hostname", "tasks.max"} {
		is.True(!kcmigrate.IsSecretKey(k))
	}
}

func TestPlan(t *testing.T) {
	is := is.New(t)
	_, err := NewPlan("p", rules.ScopeSource, []rules.Emit{{Plugin: "builtin:a", Role: "source"}}, NewEnvNames())
	is.True(err != nil) // no destination
	_, err = NewPlan("p", rules.ScopeShared, []rules.Emit{{Plugin: "builtin:a", Role: "source"}, {Plugin: "builtin:b", Role: "destination"}}, NewEnvNames())
	is.True(err != nil) // not a connector type

	p, err := NewPlan("my connector/1", rules.ScopeSource, []rules.Emit{{Plugin: "builtin:a", Role: "source"}, {Plugin: "builtin:b", Role: "destination"}}, NewEnvNames())
	is.NoErr(err)
	is.Equal(p.File, "pipelines/my_connector_1.yaml")
	p.layer = LayerConnector
	path, _, err := p.Set(SideDestination, "a/b", Literal("1"), "k1")
	is.NoErr(err)
	is.Equal(path, "/pipelines/0/connectors/1/settings/a~1b")
	_, _, err = p.Set(SideDestination, "a/b", Literal("1"), "k1") // the same key may set it again
	is.NoErr(err)
	_, _, err = p.Set(SideDestination, "a/b", Literal("2"), "k2")
	var conflict *ConflictError
	is.True(err != nil && strings.Contains(err.Error(), "already set by k1"))
	is.True(asConflict(err, &conflict))
	_, _, err = p.Set("middle", "x", Literal("1"), "k")
	is.True(err != nil)

	for _, k := range []string{"z", "m", "a"} {
		_, _, err := p.Set(SideSource, k, Literal(k), k)
		is.NoErr(err)
	}
	first, err := p.YAML("running", "d")
	is.NoErr(err)
	for range 10 {
		again, err := p.YAML("running", "d")
		is.NoErr(err)
		is.Equal(first, again)
	}
	is.True(strings.Index(string(first), "a: a") < strings.Index(string(first), "z: z")) // sorted settings
}

func asConflict(err error, target **ConflictError) bool {
	return cerrors.As(err, target)
}

// A higher layer replaces a lower one in either order, and the replaced key
// is recorded; the same layer is a conflict.
func TestPlan_Layers(t *testing.T) {
	is := is.New(t)
	p, err := NewPlan("p", rules.ScopeSource, []rules.Emit{{Plugin: "builtin:kafka", Role: "source"}, {Plugin: "builtin:kafka", Role: "destination"}}, NewEnvNames())
	is.NoErr(err)

	p.origin, p.layer = OriginWorker, LayerWorker
	_, by, err := p.Set(SideSource, "servers", Literal("w:9092"), "bootstrap.servers")
	is.NoErr(err)
	is.Equal(by, "")
	p.origin, p.layer = OriginConnector, LayerConnector
	_, by, err = p.Set(SideSource, "servers", Literal("c:9092"), "source.cluster.bootstrap.servers")
	is.NoErr(err)
	is.Equal(by, "")
	by, ok := p.supersededBy(OriginWorker, "bootstrap.servers")
	is.True(ok)
	is.Equal(by, "source.cluster.bootstrap.servers")

	// The same name from another origin is another key: a worker key never
	// replaces a connector key at a higher layer.
	p.origin, p.layer = OriginWorker, LayerWorker+1
	_, by, err = p.Set(SideSource, "servers", Literal("w:9092"), "source.cluster.bootstrap.servers")
	is.NoErr(err)
	is.Equal(by, "source.cluster.bootstrap.servers")
	p.origin = OriginConnector

	p.layer = LayerConnector + 2
	_, _, err = p.Set(SideSource, "saslMechanism", Literal("SCRAM-SHA-512"), "source.consumer.sasl.mechanism")
	is.NoErr(err)
	p.layer = LayerConnector
	_, by, err = p.Set(SideSource, "saslMechanism", Literal("PLAIN"), "source.cluster.sasl.mechanism")
	is.NoErr(err)
	is.Equal(by, "source.consumer.sasl.mechanism") // lower layer arriving later is skipped

	p.layer = LayerConnector
	_, _, err = p.Set(SideSource, "servers", Literal("d:9092"), "other.key")
	is.True(err != nil) // same layer, different key

	y, err := p.YAML("running", "")
	is.NoErr(err)
	is.True(strings.Contains(string(y), "servers: c:9092"))
	is.True(strings.Contains(string(y), "saslMechanism: SCRAM-SHA-512"))
}

// Addresses #3239. The default-setting finisher fills a default only when no
// layer owns the setting. A blocked key claims its setting and leaves it
// unset, and the finisher used to read "unset" as "free", writing the default
// at the connector layer over a claim of any lower layer. A claim at any
// layer, the worker's included, must keep the default out; a free setting
// still gets it.
func TestFinish_DefaultSettingRespectsClaims(t *testing.T) {
	newPlan := func(t *testing.T) *Plan {
		t.Helper()
		p, err := NewPlan("p", rules.ScopeSource, []rules.Emit{{Plugin: "builtin:kafka", Role: "source"}, {Plugin: "builtin:kafka", Role: "destination"}}, NewEnvNames())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	finish := rules.Action{Kind: FinishDefault, Args: map[string]string{"side": SideSource, "name": "readFromBeginning", "value": "true"}}
	for _, tt := range []struct {
		name   string
		origin string
		layer  int
		claim  bool
		write  string // a key writing the setting, if any
		want   string // "" means unset
	}{
		{"free setting gets the default", OriginConnector, LayerConnector, false, "", "true"},
		{"worker-layer claim keeps it out", OriginWorker, LayerWorker, true, "", ""},
		{"connector-layer claim keeps it out", OriginConnector, LayerConnector, true, "", ""},
		{"a written value is kept", OriginConnector, LayerConnector, false, "false", "false"},
		{"a lower written value is kept", OriginWorker, LayerWorker, false, "false", "false"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newPlan(t)
			p.origin, p.layer = tt.origin, tt.layer
			switch {
			case tt.claim:
				p.claim(SideSource, "readFromBeginning", "consumer.auto.offset.reset")
			case tt.write != "":
				if _, _, err := p.Set(SideSource, "readFromBeginning", Literal(tt.write), "consumer.auto.offset.reset"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := Finish(p, []rules.Action{finish}); err != nil {
				t.Fatal(err)
			}
			got, ok := p.connectors[0].Settings["readFromBeginning"]
			if tt.want == "" && ok {
				t.Fatalf("readFromBeginning = %q under a blocked claim, want it unset", got)
			}
			if tt.want != "" && got != tt.want {
				t.Fatalf("readFromBeginning = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFinish_MM2Topic(t *testing.T) {
	cases := []struct {
		name string
		cfg  map[string]string
		want string
	}{
		{"no alias", nil, ""}, // required upstream; require-key blocks, no prefix is guessed
		{"alias", map[string]string{"source.cluster.alias": "source"}, `source.{{ index .Metadata "opencdc.collection" }}`},
		{"alias and separator", map[string]string{"source.cluster.alias": "us-east", "replication.policy.separator": "_"}, `us-east_{{ index .Metadata "opencdc.collection" }}`},
		{"identity", map[string]string{"replication.policy.class": "org.apache.kafka.connect.mirror.IdentityReplicationPolicy", "source.cluster.alias": "x"}, `{{ index .Metadata "opencdc.collection" }}`},
		{"custom policy", map[string]string{"replication.policy.class": "com.example.Policy"}, ""},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			p, err := NewPlan("mm", rules.ScopeSource, []rules.Emit{{Plugin: "builtin:kafka", Role: "source"}, {Plugin: "builtin:kafka", Role: "destination"}}, NewEnvNames())
			is.NoErr(err)
			p.config = tt.cfg
			notes, err := Finish(p, []rules.Action{{Kind: FinishMM2Topic}})
			is.NoErr(err)
			is.Equal(len(notes), 0)
			is.Equal(p.connector(SideDestination).Settings["topic"], tt.want)
		})
	}
	is := is.New(t)
	p, _ := NewPlan("mm", rules.ScopeSource, []rules.Emit{{Plugin: "builtin:kafka", Role: "source"}, {Plugin: "builtin:kafka", Role: "destination"}}, NewEnvNames())
	p.config = map[string]string{"source.cluster.alias": "a{{b"}
	notes, err := Finish(p, []rules.Action{{Kind: FinishMM2Topic}})
	is.NoErr(err)
	is.True(len(notes) == 1 && notes[0].Blocking)
	is.Equal(notes[0].Code, kcmigrate.CodeTopicNameUnsupported.Reason())
	_, err = Finish(p, []rules.Action{{Kind: "nope"}})
	is.True(err != nil)
}

// Layers are named, so a rule file cannot place a connector key above the
// connector's producer.override./consumer.override. keys.
func TestLayerNames(t *testing.T) {
	is := is.New(t)
	for l, want := range map[string]int{"": 0, "client": 1, "cluster-client": 2, "override": 5, "fallback": 0} {
		got, err := layerOffset(rules.Action{Kind: KindSetting, Args: map[string]string{"layer": l}})
		is.NoErr(err)
		is.Equal(got, want)
	}
	for _, l := range []string{"1", "5", "9", "Override", "worker"} {
		_, err := layerOffset(rules.Action{Kind: KindSetting, Args: map[string]string{"layer": l}})
		is.True(err != nil)
		err = CheckActions([]rules.ActionRef{{File: "f.yaml", Key: "k", Action: rules.Action{Kind: KindSetting, Args: map[string]string{"side": SideSource, "name": "n", "layer": l}}}})
		is.True(err != nil)
	}
	for _, off := range layerOffsets {
		is.True(off <= layerOffsets["override"]) // nothing outranks override
	}
}
