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

// errRetiredSeller wraps every failure to use the retired seller database.
var errRetiredSeller = errors.New("retired seller database")

// retiredSeller guards the database that a seller marketplace which is switched
// off left behind. Nothing is served from it, but it still holds what a deletion
// must remove (SPEC-006 §5.16).
type retiredSeller struct {
	mu sync.Mutex
	// swept belongs to the deletion worker.
	swept bool
}

// withRetiredSeller runs fn on that database, or not at all if the marketplace
// is on or left none here; it never creates the file. It opens and closes it
// each time: only the last close takes removed rows out of the main file, and
// an operator may remove or replace the file at any time. A standby does not
// get here, and a copy left by one is not replicated any more, so it is cleaned
// like any other.
func (s *Server) withRetiredSeller(ctx context.Context, fn func(*sellermarket.Store) error) error {
	path := s.cfg.RetiredSellerDBPath()
	if path == "" {
		return nil
	}
	s.retiredSeller.mu.Lock()
	defer s.retiredSeller.mu.Unlock()
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("%w: %w", errRetiredSeller, err)
	}
	store, err := sellermarket.OpenStore(ctx, path)
	if err != nil {
		return fmt.Errorf("%w: %w", errRetiredSeller, err)
	}
	if err := errors.Join(fn(store), store.Close()); err != nil {
		return fmt.Errorf("%w: %w", errRetiredSeller, err)
	}
	return nil
}

// cleanRetiredSeller removes the accounts deleted before this start, once, from
// the worker: some were deleted by a version that skipped this database.
func (s *Server) cleanRetiredSeller(ctx context.Context) {
	if s.retiredSeller.swept {
		return
	}
	leave, ok := s.EnterBackgroundWriter()
	if !ok {
		return
	}
	defer leave()
	ctx, cancel := context.WithTimeout(ctx, deletionStepTimeout)
	defer cancel()
	err := s.withRetiredSeller(ctx, func(store *sellermarket.Store) error {
		_, err := s.closeDeletedSellers(ctx, store)
		return err
	})
	if err != nil {
		if !errors.Is(ctx.Err(), context.Canceled) {
			slog.Error("deleted accounts not removed from the retired seller database; retrying", "error", err)
		}
		return
	}
	s.retiredSeller.swept = true
}

// CloseDeletedSellers removes the offers and keys of every closed account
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
	ids, err := store.ListClosedAccountIDs(ctx)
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
