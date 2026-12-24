// Package grocerystore holds the pantry, equipment, orders and preferred store
// shoppers saved in the gateway before saved data moved to the grocery MCP
// server. No agent reads or writes it any more.
package grocerystore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"

	"github.com/aranlucas/agents/internal/storage"
	"google.golang.org/adk/v2/artifact"
)

var (
	ErrInvalid     = errors.New("invalid grocery input")
	ErrStoreClosed = errors.New("grocery store is closed")
)

const (
	// groceryLibraryApp is the app name shopping-profile files are saved under.
	groceryLibraryApp = "grocery_library"
	maxBatchItems     = 200
)

// ProductReference is the universal identity shared by catalog providers.
// ID is opaque and only meaningful within Provider.
type ProductReference struct {
	Provider string `json:"provider"`
	ID       string `json:"id"`
}

// ArtifactService adds immutable, revision-addressed saves for shopping profiles
// to the ADK artifact service. Ordinary ADK saves allocate their own versions.
type ArtifactService interface {
	artifact.Service
	SaveVersion(context.Context, *artifact.SaveRequest, int64) (*artifact.SaveResponse, error)
}

type Store struct {
	db        storage.StatementRunner
	artifacts ArtifactService
	newID     func(string) (string, error)

	shoppingSnapshotMu sync.RWMutex
	shoppingSnapshots  *shoppingProfileSnapshotScheduler
	shoppingClosed     bool
}

func NewStore(db storage.StatementRunner) *Store {
	return &Store{db: db, newID: randomID}
}

func NewStoreWithArtifacts(db storage.StatementRunner, artifacts ArtifactService) *Store {
	store := &Store{db: db, artifacts: artifacts, newID: randomID}
	store.startShoppingProfileSnapshots()
	return store
}

// Close stops background artifact work and permanently closes the store.
// A Store must not be reused after Close returns.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.shoppingSnapshotMu.Lock()
	if s.shoppingClosed {
		s.shoppingSnapshotMu.Unlock()
		return nil
	}
	s.shoppingClosed = true
	scheduler := s.shoppingSnapshots
	s.shoppingSnapshotMu.Unlock()
	if scheduler != nil {
		scheduler.close()
	}
	return nil
}

func (s *Store) ready() error {
	if s == nil || s.db == nil || s.newID == nil {
		return errors.New("grocery store is required")
	}
	s.shoppingSnapshotMu.RLock()
	closed := s.shoppingClosed
	s.shoppingSnapshotMu.RUnlock()
	if closed {
		return ErrStoreClosed
	}
	return nil
}

func normalizeProductReference(product *ProductReference, upc *string) (*ProductReference, *string, error) {
	if product == nil && upc != nil {
		trimmed := strings.TrimSpace(*upc)
		if trimmed != "" {
			product = &ProductReference{Provider: "kroger", ID: trimmed}
		}
	}
	if product == nil {
		return nil, nil, nil
	}
	provider, id := strings.TrimSpace(product.Provider), strings.TrimSpace(product.ID)
	if !validProviderID(provider) || id == "" || len(id) > 255 {
		return nil, nil, ErrInvalid
	}
	normalized := &ProductReference{Provider: provider, ID: id}
	if provider == "kroger" {
		return normalized, &normalized.ID, nil
	}
	return normalized, nil, nil
}

func validProviderID(provider string) bool {
	if provider == "" || len(provider) > 64 || provider[0] < 'a' || provider[0] > 'z' {
		return false
	}
	for index := 1; index < len(provider); index++ {
		character := provider[index]
		if (character < 'a' || character > 'z') && (character < '0' || character > '9') && character != '_' {
			return false
		}
	}
	return true
}

func changed(results []storage.Result) int64 {
	if len(results) == 0 {
		return 0
	}
	return results[0].Meta.Changes
}

func randomID(prefix string) (string, error) {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		return "", errors.New("generate grocery identifier")
	}
	return prefix + "_" + hex.EncodeToString(bytes), nil
}
