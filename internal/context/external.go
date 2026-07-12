package context

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
)

// StateStore externalizes volatile, bulky state (tool handles, credentials,
// in-progress task IDs) out of the prompt. Callers store the payload and get
// back a stable reference (ext://<id>) to inline instead of the raw value,
// keeping Rail 1 small and avoiding leaking secrets into the model context.
type StateStore struct {
	mu    sync.Mutex
	seq   uint64
	items map[string]string
}

var refRe = regexp.MustCompile(`ext://[^\s"')\]}]+`)

// NewStateStore returns an empty store.
func NewStateStore() *StateStore {
	return &StateStore{items: make(map[string]string)}
}

// Put stores payload under a fresh reference of the form ext://<kind>-<seq>.
func (s *StateStore) Put(kind, payload string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	id := fmt.Sprintf("ext-%s-%d", kind, s.seq)
	s.items[id] = payload
	return "ext://" + id
}

// Get returns the payload for a reference (with or without the ext:// prefix).
func (s *StateStore) Get(ref string) (string, bool) {
	id := strings.TrimPrefix(ref, "ext://")
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.items[id]
	return v, ok
}

// Resolve replaces every ext:// reference in text with its stored payload.
func (s *StateStore) Resolve(text string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return refRe.ReplaceAllStringFunc(text, func(match string) string {
		id := strings.TrimPrefix(match, "ext://")
		if v, ok := s.items[id]; ok {
			return v
		}
		return match
	})
}
