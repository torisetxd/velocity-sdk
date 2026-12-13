package provider

import "sync"

// Each in-flight request holds its own slot even if an idle entry is evicted.
type codexSlots[T any] struct {
	mu      sync.Mutex
	entries []codexSlot[T]
}

type codexSlot[T any] struct {
	key   string
	value *T
}

func (s *codexSlots[T]) slot(key string) *T {
	s.mu.Lock()
	defer s.mu.Unlock()
	const limit = 64
	for i, entry := range s.entries {
		if entry.key == key {
			copy(s.entries[1:i+1], s.entries[:i])
			s.entries[0] = entry
			return entry.value
		}
	}
	if len(s.entries) < limit {
		s.entries = append(s.entries, codexSlot[T]{})
	}
	copy(s.entries[1:], s.entries)
	s.entries[0] = codexSlot[T]{key: key, value: new(T)}
	return s.entries[0].value
}
