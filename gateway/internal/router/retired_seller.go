package router

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"sync"

	"github.com/augstar/macprovider-gateway/internal/sellermarket"
)

// retiredSeller is the database that a seller marketplace which is switched off
// left behind. Nothing is served from it, but it still holds what a deletion
// must remove (SPEC-006 §5.16).
type retiredSeller struct {
	mu    sync.Mutex
	store *sellermarket.Store
}

// retiredSellerStore opens that database once and removes the accounts deleted
// so far. It returns nil if the marketplace is on or never ran here, and never
// creates the file. An error is tried again on the next call. A standby does not
// get here, and a copy left by one is not replicated any more, so it is cleaned
// like any other.
func (s *Server) retiredSellerStore(ctx context.Context) (*sellermarket.Store, error) {
	path := s.cfg.RetiredSellerDBPath()
	if path == "" {
		return nil, nil
	}
	s.retiredSeller.mu.Lock()
	defer s.retiredSeller.mu.Unlock()
	if s.retiredSeller.store != nil {
		return s.retiredSeller.store, nil
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("retired seller database: %w", err)
	}
	store, err := sellermarket.OpenStore(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("retired seller database: %w", err)
	}
	if _, err := s.closeDeletedSellers(ctx, store); err != nil {
		return nil, errors.Join(fmt.Errorf("retired seller database: %w", err), store.Close())
	}
	s.retiredSeller.store = store
	return store, nil
}

// cleanRetiredSeller opens the retired database from the worker, so that the
// accounts deleted before this version do not wait for the next deletion.
func (s *Server) cleanRetiredSeller(ctx context.Context) {
	leave, ok := s.EnterBackgroundWriter()
	if !ok {
		return
	}
	defer leave()
	ctx, cancel := context.WithTimeout(ctx, deletionStepTimeout)
	defer cancel()
	if _, err := s.retiredSellerStore(ctx); err != nil && ctx.Err() == nil {
		slog.Error("deleted accounts not removed from the retired seller database; retrying", "error", err)
	}
}

// CloseDeletedSellers removes the offers and keys of every deleted account
// before a marketplace starts: its database may have been out of use while
// accounts were deleted, or come from a backup or a standby copy.
func (s *Server) CloseDeletedSellers(ctx context.Context, sm *SellerMarket) error {
	offers, err := s.closeDeletedSellers(ctx, sm.Store)
	for _, id := range offers {
		sm.Book.Invalidate(id)
	}
	return err
}

func (s *Server) closeDeletedSellers(ctx context.Context, sellers *sellermarket.Store) ([]string, error) {
	store, ok := s.store.(accountDeletionStore)
	if !ok {
		return nil, nil
	}
	ids, err := store.ListDeletedAccountIDs(ctx)
	if err != nil {
		return nil, err
	}
	var offers []string
	for _, id := range ids {
		removed, err := sellers.CloseSellerAccount(ctx, id, s.now())
		if err != nil {
			return offers, err
		}
		offers = append(offers, removed...)
	}
	return offers, nil
}
