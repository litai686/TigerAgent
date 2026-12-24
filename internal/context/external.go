package context

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
)

type StateStore struct {
	mu    sync.Mutex
	seq   uint64
	items map[string]string
}

var refRe = regexp.MustCompile(`ext://[^\s"')\]}]+`)

func NewStateStore() *StateStore {
	return &StateStore{items: make(map[string]string)}
}

func (s *StateStore) Put(kind, payload string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	id := fmt.Sprintf("ext-%s-%d", kind, s.seq)
	s.items[id] = payload
	return "ext://" + id
}

func (s *StateStore) Get(ref string) (string, bool) {
	id := strings.TrimPrefix(ref, "ext://")
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.items[id]
	return v, ok
}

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
