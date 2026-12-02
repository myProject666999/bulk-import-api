package importapi

import (
	"errors"
	"sync"
)

// ErrWriteFailed is returned by MemoryStore's injected failure mode.
var ErrWriteFailed = errors.New("injected write failure")

// MemoryStore is an in-memory MemberStore used by tests and by the examples.
// It implements TransactionalStore so an import that fails part way through
// is rolled back completely, inserts included.
//
// FailNthWrite(n) makes the n-th Put (counting from the moment the call is
// made through the life of the store) return ErrWriteFailed. A transaction
// rollback does not reset the counter, so a retry after a rollback continues
// to fail if the same ordinal is reached again; use ResetFailures first when
// a test wants the retry to succeed.
type MemoryStore struct {
	mu      sync.Mutex
	members map[string]Member
	puts    int
	failAt  int

	snapshot map[string]Member
	inTx     bool
}

// NewMemoryStore returns an empty store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{members: make(map[string]Member)}
}

// Get returns the stored record for memberNo.
func (s *MemoryStore) Get(memberNo string) (Member, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.members[memberNo]
	return m, ok
}

// Put writes one record.
func (s *MemoryStore) Put(m Member) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.puts++
	if s.failAt != 0 && s.puts == s.failAt {
		s.failAt = 0 // one-shot: the same ordinal does not fail again
		return ErrWriteFailed
	}
	s.members[m.MemberNo] = m
	return nil
}

// Delete removes one record. It is part of DeleteStore, letting the importer
// undo inserts during a non-transactional batch.
func (s *MemoryStore) Delete(memberNo string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.members, memberNo)
	return nil
}

// FailNthWrite makes the n-th Put from now (1-based) fail and restarts the
// Put counter. n <= 0 disables the injection.
func (s *MemoryStore) FailNthWrite(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failAt = n
	s.puts = 0
}

// FailNextWrite is shorthand for FailNthWrite(1).
func (s *MemoryStore) FailNextWrite() {
	s.FailNthWrite(1)
}

// ResetFailures disables failure injection and restarts the Put counter.
func (s *MemoryStore) ResetFailures() {
	s.FailNthWrite(0)
}

// Puts reports how many Put calls have been made since the counter was reset.
func (s *MemoryStore) Puts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.puts
}

// All returns a copy of every stored record, keyed by member_no.
func (s *MemoryStore) All() map[string]Member {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]Member, len(s.members))
	for k, v := range s.members {
		out[k] = v
	}
	return out
}

// Len returns the number of stored records.
func (s *MemoryStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.members)
}

// Begin starts a transaction by snapshotting the current contents.
func (s *MemoryStore) Begin() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inTx {
		return errors.New("transaction already open")
	}
	s.snapshot = make(map[string]Member, len(s.members))
	for k, v := range s.members {
		s.snapshot[k] = v
	}
	s.inTx = true
	return nil
}

// Commit keeps the writes made during the transaction.
func (s *MemoryStore) Commit() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.inTx {
		return errors.New("no open transaction")
	}
	s.snapshot = nil
	s.inTx = false
	return nil
}

// Rollback restores the contents captured by Begin.
func (s *MemoryStore) Rollback() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.inTx {
		return errors.New("no open transaction")
	}
	s.members = s.snapshot
	s.snapshot = nil
	s.inTx = false
	return nil
}
