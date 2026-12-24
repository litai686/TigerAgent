package csync

import (
	"iter"
	"sync/atomic"
)

func NewVersionedMap[K comparable, V any]() *VersionedMap[K, V] {
	return &VersionedMap[K, V]{
		m: NewMap[K, V](),
	}
}

type VersionedMap[K comparable, V any] struct {
	m *Map[K, V]
	v atomic.Uint64
}

func (m *VersionedMap[K, V]) Get(key K) (V, bool) {
	return m.m.Get(key)
}

func (m *VersionedMap[K, V]) Set(key K, value V) {
	m.m.Set(key, value)
	m.v.Add(1)
}

func (m *VersionedMap[K, V]) Del(key K) {
	m.m.Del(key)
	m.v.Add(1)
}

func (m *VersionedMap[K, V]) Seq2() iter.Seq2[K, V] {
	return m.m.Seq2()
}

func (m *VersionedMap[K, V]) Copy() map[K]V {
	return m.m.Copy()
}

func (m *VersionedMap[K, V]) Len() int {
	return m.m.Len()
}

func (m *VersionedMap[K, V]) Version() uint64 {
	return m.v.Load()
}
