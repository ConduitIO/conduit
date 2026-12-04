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
	"sort"
	"time"

	"github.com/goccy/go-json"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// TopicRecord is a record of an offsets topic.
type TopicRecord struct {
	Key, Value []byte
}

// ResolveTopic applies the offsets topic's semantics to its records, in log
// order: the last value per key wins and a tombstone (a nil value) deletes the
// key. A key is a JSON array [connector, partition]. It then selects the
// connector's offset like the REST source does. A key that is not that shape
// belongs to something else and is ignored; a key of that shape for this
// connector whose value is not an object is not: it is skipped as an offset
// the same way a null is, never guessed at.
func ResolveTopic(records []TopicRecord, topic, connector, server string) (Found, error) {
	last := map[string][]byte{}
	for _, r := range records {
		if r.Value == nil {
			delete(last, string(r.Key))
			continue
		}
		last[string(r.Key)] = r.Value
	}
	keys := make([]string, 0, len(last))
	for k := range last {
		keys = append(keys, k)
	}
	sort.Strings(keys) // a stable order for the ambiguity message and tests

	var entries []Entry
	keyOf := map[int]string{}
	for _, k := range keys {
		var kv []json.RawMessage
		if json.Unmarshal([]byte(k), &kv) != nil || len(kv) != 2 {
			continue
		}
		var name string
		if json.Unmarshal(kv[0], &name) != nil || name != connector {
			continue
		}
		keyOf[len(entries)] = k
		entries = append(entries, Entry{Partition: kv[1], Offset: last[k]})
	}
	// Select works on entries; remember which key the chosen one had.
	e, err := Select(connector, server, entries)
	if err != nil {
		return Found{}, err
	}
	var key string
	for i, c := range entries {
		if bytes.Equal(c.Partition, e.Partition) && bytes.Equal(c.Offset, e.Offset) {
			key = keyOf[i]
			break
		}
	}
	return Found{Source: SourceTopic, Topic: topic, Key: key, Connector: connector, Partition: e.Partition, Offset: e.Offset}, nil
}

// endTracker proves a topic read reached the end of every partition.
//
// A partition is complete when it is empty (earliest == end), or when the last
// record seen is the one just before end (the log's last stable offset). A
// partition whose last record is earlier than end-1 is not proven complete:
// the gap can be a transaction marker (KIP-618 exactly-once offsets) or a
// record not yet fetched, and this reader cannot tell them apart. Invariant 3:
// that is a refusal, never "what we had".
type endTracker struct {
	earliest, end map[int32]int64
	last          map[int32]int64 // last record offset seen, per partition
}

func newEndTracker(earliest, end map[int32]int64) *endTracker {
	return &endTracker{earliest: earliest, end: end, last: map[int32]int64{}}
}

func (t *endTracker) see(partition int32, offset int64) {
	if cur, ok := t.last[partition]; !ok || offset > cur {
		t.last[partition] = offset
	}
}

// incomplete lists the partitions not proven complete, ascending.
func (t *endTracker) incomplete() []int32 {
	var out []int32
	for p, end := range t.end {
		if end <= t.earliest[p] {
			continue
		}
		if last, ok := t.last[p]; ok && last+1 == end {
			continue
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// TopicConfig configures ReadTopic.
type TopicConfig struct {
	Brokers []string
	Topic   string
	// Timeout bounds the whole read; zero means two minutes.
	Timeout time.Duration
	// ClientOpts are extra franz-go options (security), applied last.
	ClientOpts []kgo.Opt
}

// ReadTopic reads the offsets topic with read_committed, every partition, up
// to the last stable offset, then resolves the connector's offset. It sends
// no commits and joins no group.
func ReadTopic(ctx context.Context, cfg TopicConfig, connector, server string) (Found, error) {
	if len(cfg.Brokers) == 0 || cfg.Topic == "" {
		return Found{}, unreachable("--offsets-from topic needs --bootstrap-servers and an offsets topic", "pass --bootstrap-servers and --offsets-topic (connect-offsets, or the worker's or connector's offsets.storage.topic)")
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	opts := append([]kgo.Opt{
		kgo.SeedBrokers(cfg.Brokers...),
		kgo.ConsumeTopics(cfg.Topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.FetchIsolationLevel(kgo.ReadCommitted()),
	}, cfg.ClientOpts...)
	cl, err := kgo.NewClient(opts...)
	if err != nil {
		return Found{}, unreachable(fmt.Sprintf("cannot create a Kafka client: %v", err), "check --bootstrap-servers")
	}
	defer cl.Close()

	parts, err := topicPartitions(ctx, cl, cfg.Topic)
	if err != nil {
		return Found{}, err
	}
	earliest, err := listOffsets(ctx, cl, cfg.Topic, parts, -2)
	if err != nil {
		return Found{}, err
	}
	end, err := listOffsets(ctx, cl, cfg.Topic, parts, -1) // latest = the last stable offset under read_committed
	if err != nil {
		return Found{}, err
	}

	tr := newEndTracker(earliest, end)
	var recs []TopicRecord
	for len(tr.incomplete()) > 0 {
		fetches := cl.PollFetches(ctx)
		if err := ctx.Err(); err != nil {
			return Found{}, unreachable(fmt.Sprintf("the offsets topic %q was not read to its end within %s (partitions %v still open)", cfg.Topic, cfg.Timeout, tr.incomplete()),
				"the read stops rather than use a partial topic. If the topic holds exactly-once transaction markers after the last offset, read the offsets over REST (--offsets-from rest) or save them (--offsets-from file)")
		}
		if fetches.IsClientClosed() {
			return Found{}, unreachable("the Kafka client closed during the read", "retry")
		}
		for _, fe := range fetches.Errors() {
			return Found{}, unreachable(fmt.Sprintf("reading %s partition %d: %v", fe.Topic, fe.Partition, fe.Err), "check --bootstrap-servers, the topic's ACLs and that the topic exists")
		}
		fetches.EachRecord(func(r *kgo.Record) {
			recs = append(recs, TopicRecord{Key: r.Key, Value: r.Value})
			tr.see(r.Partition, r.Offset)
		})
	}
	return ResolveTopic(recs, cfg.Topic, connector, server)
}

func topicPartitions(ctx context.Context, cl *kgo.Client, topic string) ([]int32, error) {
	req := kmsg.NewPtrMetadataRequest()
	rt := kmsg.NewMetadataRequestTopic()
	rt.Topic = &topic
	req.Topics = append(req.Topics, rt)
	resp, err := req.RequestWith(ctx, cl)
	if err != nil {
		return nil, unreachable(fmt.Sprintf("cannot read topic metadata: %v", err), "check --bootstrap-servers")
	}
	for _, t := range resp.Topics {
		if t.Topic == nil || *t.Topic != topic {
			continue
		}
		if t.ErrorCode != 0 {
			return nil, unreachable(fmt.Sprintf("offsets topic %q: broker error %d (%s)", topic, t.ErrorCode, kerr.ErrorForCode(t.ErrorCode)), "check --offsets-topic and the topic's ACLs")
		}
		var parts []int32
		for _, p := range t.Partitions {
			parts = append(parts, p.Partition)
		}
		if len(parts) == 0 {
			return nil, unreachable(fmt.Sprintf("offsets topic %q reports no partitions", topic), "check --offsets-topic")
		}
		return parts, nil
	}
	return nil, unreachable(fmt.Sprintf("offsets topic %q is not in the broker's metadata", topic), "check --offsets-topic")
}

// listOffsets returns the offset at timestamp ts (-2 earliest, -1 latest) of
// each partition, with read_committed isolation.
func listOffsets(ctx context.Context, cl *kgo.Client, topic string, parts []int32, ts int64) (map[int32]int64, error) {
	req := kmsg.NewPtrListOffsetsRequest()
	req.ReplicaID = -1
	req.IsolationLevel = 1
	rt := kmsg.NewListOffsetsRequestTopic()
	rt.Topic = topic
	for _, p := range parts {
		rp := kmsg.NewListOffsetsRequestTopicPartition()
		rp.Partition = p
		rp.CurrentLeaderEpoch = -1
		rp.Timestamp = ts
		rt.Partitions = append(rt.Partitions, rp)
	}
	req.Topics = append(req.Topics, rt)
	resp, err := req.RequestWith(ctx, cl)
	if err != nil {
		return nil, unreachable(fmt.Sprintf("cannot list offsets of %q: %v", topic, err), "check --bootstrap-servers")
	}
	out := map[int32]int64{}
	for _, t := range resp.Topics {
		for _, p := range t.Partitions {
			if p.ErrorCode != 0 {
				return nil, unreachable(fmt.Sprintf("offsets topic %q partition %d: broker error %d (%s)", topic, p.Partition, p.ErrorCode, kerr.ErrorForCode(p.ErrorCode)), "check the topic's ACLs and the cluster's health")
			}
			out[p.Partition] = p.Offset
		}
	}
	if len(out) != len(parts) {
		return nil, unreachable(fmt.Sprintf("the broker answered for %d of %d partitions of %q", len(out), len(parts), topic), "retry; a partition without a leader is not read as empty")
	}
	return out, nil
}
