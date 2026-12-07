package widget

import (
	"sync"

	"github.com/conduitio/conduit-commons/opencdc"
)

// This file is the template's stand-in for the system your connector talks
// to. It is an append-only list of records held in memory, so that the
// generated source and destination work end to end (and pass the SDK's
// acceptance suite) before you have written any integration code.
//
// Replace it, and the calls to GetStore in source.go and destination.go, with
// your real client. The in-memory store survives a source being closed and
// opened again inside one process, which is what the acceptance suite's
// restart cases need. A real backend has to survive the same thing: a
// restarted source must resume from the position it is given and neither skip
// nor invent records.

// stores holds the in-memory stores by name. Source and destination find their
// store through the name in Config.Store, and the acceptance test
// reaches the same store through GetStore.
var stores = struct {
	sync.Mutex
	m map[string]*Store
}{m: map[string]*Store{}}

// GetStore returns the store with the given name, creating it if needed.
func GetStore(name string) *Store {
	stores.Lock()
	defer stores.Unlock()
	s, ok := stores.m[name]
	if !ok {
		s = &Store{}
		stores.m[name] = s
	}
	return s
}

// ResetStore drops the store with the given name.
func ResetStore(name string) {
	stores.Lock()
	defer stores.Unlock()
	delete(stores.m, name)
}

// Store is an append-only list of records. It is safe for concurrent use.
type Store struct {
	mu   sync.Mutex
	recs []opencdc.Record
}

// Append adds copies of recs to the end of the store.
func (s *Store) Append(recs ...opencdc.Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range recs {
		s.recs = append(s.recs, r.Clone())
	}
}

// Len returns the number of records in the store.
func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.recs)
}

// All returns copies of all records in the store.
func (s *Store) All() []opencdc.Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]opencdc.Record, len(s.recs))
	for i, r := range s.recs {
		out[i] = r.Clone()
	}
	return out
}

// at returns a copy of the record at offset, or false if there is none yet.
func (s *Store) at(offset int) (opencdc.Record, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if offset >= len(s.recs) {
		return opencdc.Record{}, false
	}
	return s.recs[offset].Clone(), true
}
