package atto

import (
	"context"
	"errors"
	"strings"
	"sync"
)

type AttoSettlementKey struct {
	Network string
	Hash    string // Canonical uppercase native block hash.
}

type AttoSettlementState string

const (
	InFlight  AttoSettlementState = "in-flight"
	Pending   AttoSettlementState = "pending"
	Confirmed AttoSettlementState = "confirmed"
	Rejected  AttoSettlementState = "rejected"
)

// AttoRecoveryBinding identifies the authenticated facilitator caller and original operation.
type AttoRecoveryBinding struct {
	CallerScope    string
	RequestBinding string
}

type AttoSettlementAttribution struct {
	AttoRecoveryBinding
	Identifier string // Empty when the original claim had no identifier.
}

type AttoSettlementClaim struct {
	ID           string
	State        AttoSettlementState
	Terms        string
	Recovery     *AttoSettlementAttribution
	ResolutionID string
}

var ErrSettlementStoreFull = errors.New("the Atto settlement store is at capacity")

// AttoSettlementStore must be durable and shared across production replicas.
// Claim atomically inserts the key, terms and attribution or returns a snapshot
// of the competing claim. It returns (nil, nil) only after inserting the claim,
// and ErrSettlementStoreFull only when no insertion took place.
// Transition compares the id and state and writes the new state and terminal
// resolution id atomically. Release removes a claim only while it is in-flight
// and its id matches. A read used to reconcile lost acknowledgments must observe
// committed writes. Keep unresolved claims until their canonical outcome is known.
type AttoSettlementStore interface {
	Get(ctx context.Context, key AttoSettlementKey) (*AttoSettlementClaim, error)
	Claim(ctx context.Context, key AttoSettlementKey, claim AttoSettlementClaim) (*AttoSettlementClaim, error)
	Transition(ctx context.Context, key AttoSettlementKey, id string, from, to AttoSettlementState, resolutionID string) (bool, error)
	Release(ctx context.Context, key AttoSettlementKey, id string) error
}

// DurableAttoSettlementStore attests that claims and recovery attribution
// persist across process restarts and are shared by all facilitator replicas.
type DurableAttoSettlementStore interface {
	AttoSettlementStore
	Durable() bool
}

// InMemoryAttoSettlementStore is bounded process-local storage for development.
type InMemoryAttoSettlementStore struct {
	mu       sync.Mutex
	entries  map[AttoSettlementKey]AttoSettlementClaim
	capacity int
}

var _ AttoSettlementStore = (*InMemoryAttoSettlementStore)(nil)

func NewInMemoryAttoSettlementStore(maxEntries int) (*InMemoryAttoSettlementStore, error) {
	if maxEntries <= 0 {
		return nil, errors.New("the Atto settlement store capacity must be positive")
	}
	return &InMemoryAttoSettlementStore{entries: make(map[AttoSettlementKey]AttoSettlementClaim), capacity: maxEntries}, nil
}

func normalizeKey(key AttoSettlementKey) AttoSettlementKey {
	key.Hash = strings.ToUpper(key.Hash)
	return key
}

func cloneClaim(claim AttoSettlementClaim) *AttoSettlementClaim {
	if claim.Recovery != nil {
		recovery := *claim.Recovery
		claim.Recovery = &recovery
	}
	return &claim
}

func (s *InMemoryAttoSettlementStore) Get(_ context.Context, key AttoSettlementKey) (*AttoSettlementClaim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	claim, ok := s.entries[normalizeKey(key)]
	if !ok {
		return nil, nil
	}
	return cloneClaim(claim), nil
}

func (s *InMemoryAttoSettlementStore) Claim(_ context.Context, key AttoSettlementKey, claim AttoSettlementClaim) (*AttoSettlementClaim, error) {
	key = normalizeKey(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.entries[key]; ok {
		return cloneClaim(existing), nil
	}
	if len(s.entries) >= s.capacity {
		for candidate, record := range s.entries {
			if record.State == Confirmed || record.State == Rejected {
				delete(s.entries, candidate)
				break
			}
		}
		if len(s.entries) >= s.capacity {
			return nil, ErrSettlementStoreFull
		}
	}
	s.entries[key] = *cloneClaim(claim)
	return nil, nil
}

func (s *InMemoryAttoSettlementStore) Transition(_ context.Context, key AttoSettlementKey, id string, from, to AttoSettlementState, resolutionID string) (bool, error) {
	if (from != InFlight || to != Pending || resolutionID != "") &&
		(from != Pending || (to != Confirmed && to != Rejected) || resolutionID == "") {
		return false, errors.New("invalid Atto settlement transition")
	}
	key = normalizeKey(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	claim, ok := s.entries[key]
	if !ok || claim.ID != id || claim.State != from {
		return false, nil
	}
	claim.State = to
	claim.ResolutionID = resolutionID
	s.entries[key] = claim
	return true, nil
}

func (s *InMemoryAttoSettlementStore) Release(_ context.Context, key AttoSettlementKey, id string) error {
	key = normalizeKey(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	if claim, ok := s.entries[key]; ok && claim.ID == id && claim.State == InFlight {
		delete(s.entries, key)
	}
	return nil
}
