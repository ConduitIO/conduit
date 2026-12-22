// Copyright © 2022 Meroxa, Inc.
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

package connector

import (
	"context"
	"strings"
	"time"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/goccy/go-json"
)

const (
	// storeKeyPrefix is added to all keys before storing them in store. Do not
	// change unless you know what you're doing and you have a migration plan in
	// place.
	storeKeyPrefix = "connector:instance:"
)

// Store handles the persistence and fetching of connectors.
type Store struct {
	db     database.DB
	logger log.CtxLogger
}

func NewStore(db database.DB, logger log.CtxLogger) *Store {
	s := &Store{
		db:     db,
		logger: logger.WithComponent("connector.Store"),
	}
	s.migratePre041(context.Background())
	return s
}

// Until (including) v0.4.0 the connector prefix was connector:connector:
// we changed the prefix to be in line with the pipeline and processor entities,
// we also changed the field names (no more X prefix), this function migrates
// old connector to the new format and new prefix.
func (s *Store) migratePre041(ctx context.Context) {
	const pre041prefix = "connector:connector:"

	pre041keys, err := s.db.GetKeys(ctx, pre041prefix)
	if err != nil {
		s.logger.Warn(ctx).Err(err).Msg("failed to migrate connectors, if you just upgraded to v0.4.x old connectors might not be loaded correctly")
		return
	}
	if len(pre041keys) == 0 {
		return
	}

	s.logger.Info(ctx).Msgf("found %d pre-v0.4.1 connectors in store, migrating them now...", len(pre041keys))

	type connectorPre041 struct {
		Type string
		Data struct {
			XID     string
			XConfig struct {
				Name         string
				Settings     map[string]string
				Plugin       string
				PipelineID   string
				ProcessorIDs []string
			}
			XState         json.RawMessage
			XProvisionedBy int
			XCreatedAt     time.Time
			XUpdatedAt     time.Time
		}
	}

	for _, key := range pre041keys {
		s.logger.Debug(ctx).Msgf("migrating connector with ID %v", key)

		// fetch old connector
		raw, err := s.db.Get(ctx, key)
		if err != nil {
			s.logger.Warn(ctx).Err(cerrors.Errorf("failed to get old connector with ID %v: %w", key, err)).Send()
			continue
		}

		// decode old connector into new connector
		var old connectorPre041
		err = json.Unmarshal(raw, &old)
		if err != nil {
			s.logger.Warn(ctx).Err(cerrors.Errorf("failed to unmarshal old connector with ID %v: %w", key, err)).Send()
			continue
		}
		connType, ok := map[string]Type{
			TypeSource.String():      TypeSource,
			TypeDestination.String(): TypeDestination,
		}[old.Type]
		if !ok {
			s.logger.Warn(ctx).Err(cerrors.Errorf("invalid type of old connector with ID %v: %v", key, old.Type)).Send()
			continue
		}
		instance := &Instance{
			ID:   old.Data.XID,
			Type: connType,
			Config: Config{
				Name:     old.Data.XConfig.Name,
				Settings: old.Data.XConfig.Settings,
			},
			PipelineID:    old.Data.XConfig.PipelineID,
			Plugin:        old.Data.XConfig.Plugin,
			ProcessorIDs:  old.Data.XConfig.ProcessorIDs,
			ProvisionedBy: ProvisionType(old.Data.XProvisionedBy),
			State:         old.Data.XState,
			CreatedAt:     old.Data.XCreatedAt,
			UpdatedAt:     old.Data.XUpdatedAt,
		}

		// store new connector in db
		err = s.Set(ctx, instance.ID, instance)
		if err != nil {
			s.logger.Warn(ctx).Err(cerrors.Errorf("failed to store new connector with ID %v: %w", key, err)).Send()
			continue
		}

		// delete old connector from db
		err = s.db.Set(ctx, key, nil)
		if err != nil {
			s.logger.Warn(ctx).Err(cerrors.Errorf("failed to delete old connector with ID %v: %w", key, err)).Send()
			continue
		}
	}
}

// PrepareSet encodes the connector instance and returns a function that stores
// the connector. This can be used to prepare everything needed to store an
// instance without actually storing it yet.
func (s *Store) PrepareSet(id string, instance *Instance) (func(context.Context) error, error) {
	if id == "" {
		return nil, cerrors.Errorf("can't store connector: %w", cerrors.ErrEmptyID)
	}

	// Reads the mutable fields under dataMu, then shares the maps and slices
	// with the closure below. That is safe because writers replace them rather
	// than edit them (instance_data.go). The caller may hold the Instance lock
	// (Source and Destination do, across Persist); dataMu is taken inside it.
	unlock := func() {} //nolint:ineffassign,staticcheck,wastedassign // the guard below is removable; the mutant keeps this no-op
	// guard: connector-instance-prepareset-lock tests=^TestInstance_DataLock_TakeLock$
	unlock = instance.dataRLock()
	icopy := Instance{
		ID:   instance.ID,
		Type: instance.Type,
		Config: Config{
			Name:     instance.Config.Name,
			Settings: instance.Config.Settings,
		},
		PipelineID:        instance.PipelineID,
		Plugin:            instance.Plugin,
		ProcessorIDs:      instance.ProcessorIDs,
		ProvisionedBy:     instance.ProvisionedBy,
		State:             instance.State,
		CreatedAt:         instance.CreatedAt,
		UpdatedAt:         instance.UpdatedAt,
		LastActiveConfig:  instance.LastActiveConfig,
		FirstStartPending: instance.FirstStartPending,
	}
	unlock()

	return func(ctx context.Context) error {
		raw, err := s.encode(&icopy)
		if err != nil {
			return err
		}
		key := s.addKeyPrefix(id)

		err = s.db.Set(ctx, key, raw)
		if err != nil {
			return cerrors.Errorf("failed to store connector with ID %q: %w", id, err)
		}
		return nil
	}, nil
}

// Set stores connector under the key id and returns nil on success, error
// otherwise.
func (s *Store) Set(ctx context.Context, id string, c *Instance) error {
	prepared, err := s.PrepareSet(id, c)
	if err != nil {
		return err
	}
	return prepared(ctx)
}

// Delete deletes connector under the key id and returns nil on success, error
// otherwise.
func (s *Store) Delete(ctx context.Context, id string) error {
	if id == "" {
		return cerrors.Errorf("can't delete connector: %w", cerrors.ErrEmptyID)
	}

	key := s.addKeyPrefix(id)

	err := s.db.Set(ctx, key, nil)
	if err != nil {
		return cerrors.Errorf("failed to delete connector with ID %q: %w", id, err)
	}

	return nil
}

// Get will return the connector for a given id or an error.
func (s *Store) Get(ctx context.Context, id string) (*Instance, error) {
	key := s.addKeyPrefix(id)

	raw, err := s.db.Get(ctx, key)
	if err != nil {
		return nil, cerrors.Errorf("failed to get connector with ID %q: %w", id, err)
	}
	if len(raw) == 0 {
		return nil, cerrors.Errorf("database returned empty connector for ID %q", id)
	}

	return s.decode(raw)
}

// GetAll returns all connectors stored in the database.
func (s *Store) GetAll(ctx context.Context) (map[string]*Instance, error) {
	prefix := s.addKeyPrefix("")
	keys, err := s.db.GetKeys(ctx, prefix)
	if err != nil {
		return nil, cerrors.Errorf("failed to retrieve keys: %w", err)
	}
	connectors := make(map[string]*Instance)
	for _, key := range keys {
		raw, err := s.db.Get(ctx, key)
		if err != nil {
			return nil, cerrors.Errorf("failed to get connector with ID %q: %w", key, err)
		}
		c, err := s.decode(raw)
		if err != nil {
			return nil, cerrors.Errorf("failed to decode connector with ID %q: %w", key, err)
		}
		connectors[s.trimKeyPrefix(key)] = c
	}

	return connectors, nil
}

// store is namespaced, meaning that keys all have the same prefix.
// You can pass this a blank string to get the prefix key for all connectors.
func (*Store) addKeyPrefix(id string) string {
	return storeKeyPrefix + id
}

func (*Store) trimKeyPrefix(key string) string {
	return strings.TrimPrefix(key, storeKeyPrefix)
}

// encode a connector from Connector to []byte.
//
// A connector whose first start is pending is written with a
// LastActiveConfig that an older Conduit cannot use (#3816, #3818; see
// pendingActiveConfig). decode turns it back into "no LastActiveConfig". c must
// be a copy the caller owns (PrepareSet).
func (*Store) encode(c *Instance) ([]byte, error) {
	if c.FirstStartPending {
		// Invariant 3 (#3816): an older version must neither send "created"
		// to a pending connector nor "deleted" when it deletes one.
		// guard: connector-store-pending-start-hides-created-from-older-versions tests=^TestStore_FirstStartPending_OlderVersion(RefusesStart|DeleteNeedsForce)$
		c.LastActiveConfig = pendingActiveConfig(c.Config)
	}
	b, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}

	return b, nil
}

// decode a connector from []byte to Connector. It uses the Builder to
// initialize the connector making it ready to be used.
func (s *Store) decode(raw []byte) (*Instance, error) {
	conn := &Instance{}
	err := json.Unmarshal(raw, &conn)
	if err != nil {
		return nil, err
	}
	// Invariant 3 (#3816): the LastActiveConfig of a pending connector is the
	// one encode wrote for older versions, not a recorded start; keeping it
	// would withhold "created" from a new pipeline's first start. The pending
	// key also marks it after an older version dropped FirstStartPending by
	// rewriting the record: v0.21 to v0.23 cannot start a connector that
	// carries it (pendingActiveConfig), so it has still never started.
	// guard: connector-store-pending-start-reads-unstarted tests=^TestStore_FirstStartPending_(RoundTrip|FlagDroppedByOlderVersion_StillPending)$
	if _, marked := conn.LastActiveConfig.Settings[FirstStartPendingSettingKey]; conn.FirstStartPending || marked {
		conn.FirstStartPending = true
		conn.LastActiveConfig = Config{}
	}

	if conn.State != nil {
		// Instance.State is of type any, so unmarshalling a JSON populates it
		// with a map[string]any. After we know the connector type we can
		// convert it to the proper state struct. The simplest way is to marshal
		// it back into JSON and then unmarshal into the proper state type.
		switch conn.Type {
		case TypeSource:
			var state SourceState
			stateJSON, _ := json.Marshal(conn.State)
			err := json.Unmarshal(stateJSON, &state)
			if err != nil {
				return nil, err
			}
			conn.State = state
		case TypeDestination:
			var state DestinationState
			stateJSON, _ := json.Marshal(conn.State)
			err := json.Unmarshal(stateJSON, &state)
			if err != nil {
				return nil, err
			}
			conn.State = state
		default:
			return nil, ErrInvalidConnectorType
		}
	}

	return conn, nil
}

// FirstStartPendingSettingKey is the settings key that marks the stored
// LastActiveConfig of a connector whose first start is pending (#3816,
// #3818). It is deliberately outside the reserved "conduit." namespace:
// v0.21 to v0.23 strip reserved keys from lifecycle-event settings before
// resolving them, and the key must reach that resolution (see
// firstStartPendingSettingValue). It never reaches a plugin from this version
// (Instance.pluginSettings strips it).
const FirstStartPendingSettingKey = "conduit-internal.firstStartPending"

// firstStartPendingSettingValue is a malformed environment reference on
// purpose. v0.21 to v0.23 resolve the previous settings of a lifecycle event
// through env.ResolveSettings, and a malformed "${...}" fails it whatever the
// operator's env.allow says (parseRef: only ${NAME} is supported). There, the
// failure refuses a start before the "created" event (so it cannot send
// "created" and then lose its asynchronous LastActiveConfig write to a crash),
// and it refuses a plain delete with connector.delete_hook_unresolvable
// (checkDeleteHook), while a forced delete deletes the connector without
// "deleted" (so a Postgres source whose slot name another connector uses
// does not drop that slot). See ConduitIO/conduit#3816 and #3818.
const firstStartPendingSettingValue = "${conduit-internal: first start pending, written by Conduit v0.24 or later, see ConduitIO/conduit#3816}"

// pendingActiveConfig is the LastActiveConfig encode stores for a pending
// connector: its config plus the pending key. Older versions compare it with
// the config as different, and fail to resolve it.
func pendingActiveConfig(cfg Config) Config {
	settings := make(map[string]string, len(cfg.Settings)+1)
	for k, v := range cfg.Settings {
		settings[k] = v
	}
	settings[FirstStartPendingSettingKey] = firstStartPendingSettingValue
	return Config{Name: cfg.Name, Settings: settings}
}
