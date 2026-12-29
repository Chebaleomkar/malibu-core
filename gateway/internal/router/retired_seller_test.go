package router

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// A marketplace that is switched off still holds sellers' vendor keys: a
// deletion removes them there, and one that starts again serves none of them.
func TestDeletionCleansTheRetiredSellerDatabase(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.pickProvider(t)
	ctx := context.Background()
	e.srv.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"blockers":[],"erased":true,"complete":true}`), nil
	})}
	db, err := sql.Open("sqlite", e.smPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	seller := func() string {
		t.Helper()
		priv, _ := secp256k1.GeneratePrivateKey()
		addr, nonce, sig := e.signedChallenge(t, priv)
		_, out := e.do(t, http.MethodPost, "/v1/seller/auth/keys", "", map[string]any{"address": addr, "nonce": nonce, "signature": sig})
		key, _ := out["api_key"].(string)
		id, _ := out["seller_account_id"].(string)
		if status, out := e.do(t, http.MethodPost, "/v1/seller/offers", key, map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "ack_provider_terms": true, "ack_persists_state": true, "model": e.model, "discount_percent": 50}); status/100 != 2 {
			t.Fatalf("offer: %d %v", status, out)
		}
		// The next seller lists the same test key.
		if _, err := db.Exec(`UPDATE seller_offers SET key_fingerprint = id`); err != nil {
			t.Fatal(err)
		}
		return id
	}
	offers := func(id string) int {
		t.Helper()
		got, err := e.sm.Store.ListOffersByAccount(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}
	begin := func(id string) {
		t.Helper()
		store := e.srv.store.(accountDeletionStore)
		if err := errors.Join(store.BeginAccountDeletion(ctx, storage.AccountDeletionRequest{AccountID: id, WalletSeller: true, Note: "t", RequestID: "r", AuditEventID: "a_" + id, Now: fixedNow()}),
			store.MarkAccountDeletionDone(ctx, id, fixedNow())); err != nil {
			t.Fatal(err)
		}
	}
	earlier, now, kept, later := seller(), seller(), seller(), seller()
	begin(earlier)

	e.srv.sellerMarket.Store(nil)
	e.srv.cfg.SellerMarketplace = config.SellerMarketplaceConfig{DBPath: e.smPath}
	e.srv.workAccountDeletions(ctx, e.srv.store.(accountDeletionStore))
	if offers(earlier) != 0 || offers(now) != 1 {
		t.Fatalf("after the first run: deleted %d, live %d", offers(earlier), offers(now))
	}

	del := func() (int, map[string]any) {
		return e.do(t, http.MethodPost, adminAccountDeletionPath, e.srv.cfg.Coordinator.OperatorKey, map[string]any{"account_id": now, "confirm": now, "note": "ticket 42"})
	}
	if _, err := db.Exec(`CREATE TRIGGER fault BEFORE UPDATE ON seller_api_keys BEGIN SELECT RAISE(ABORT, 'fault'); END`); err != nil {
		t.Fatal(err)
	}
	if status, out := del(); status != http.StatusOK || out["status"] != "in_progress" {
		t.Fatalf("a failed clean-up must keep the deletion open: %d %v", status, out)
	}
	if _, err := db.Exec(`DROP TRIGGER fault`); err != nil {
		t.Fatal(err)
	}
	if status, out := del(); status != http.StatusOK || out["status"] != "deleted" || offers(now) != 0 || offers(kept) != 1 {
		t.Fatalf("delete: %d %v, left %d, other seller %d", status, out, offers(now), offers(kept))
	}

	begin(later)
	if err := e.srv.CloseDeletedSellers(ctx, e.sm); err != nil || offers(later) != 0 || offers(kept) != 1 {
		t.Fatalf("before a new start: %v, left %d, other seller %d", err, offers(later), offers(kept))
	}
}

func TestRetiredSellerDatabaseIsNeverCreated(t *testing.T) {
	e := newDeletionEnv(t)
	path := filepath.Join(filepath.Dir(e.cfg.Storage.DBPath), "seller-market.db")
	if got := e.cfg.RetiredSellerDBPath(); got != path {
		t.Fatalf("path %q, want %q", got, path)
	}
	if code, out := e.delete(t, deletionTestAccount); code != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("delete: %d %v", code, out)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the file must not appear: %v", err)
	}
	on := e.cfg
	on.SellerMarketplace.Enabled = true
	if got := on.RetiredSellerDBPath(); got != "" {
		t.Fatalf("while the marketplace is on: %q", got)
	}
}
