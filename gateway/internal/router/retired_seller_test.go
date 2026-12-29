package router

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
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
		if err := store.BeginAccountDeletion(ctx, storage.AccountDeletionRequest{AccountID: id, WalletSeller: true, Note: "t", RequestID: "r", AuditEventID: "a_" + id, Now: fixedNow()}); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(id string) {
		t.Helper()
		store := e.srv.store.(accountDeletionStore)
		if err := errors.Join(store.EraseDeletedAccount(ctx, id, fixedNow()), store.MarkAccountDeletionDone(ctx, id, fixedNow())); err != nil {
			t.Fatal(err)
		}
		if state, err := store.LookupAccountDeletion(ctx, id); err != nil || state.DoneAt.IsZero() {
			t.Fatalf("not finished: %+v %v", state, err)
		}
	}
	earlier, now, kept, later, refused := seller(), seller(), seller(), seller(), seller()
	begin(earlier)
	finish(earlier)
	begin(refused)
	if err := e.srv.store.(accountDeletionStore).DeferAccountDeletion(ctx, refused, deletionStepBillingBlocked, fixedNow()); err != nil {
		t.Fatal(err)
	}

	e.srv.sellerMarket.Store(nil)
	e.srv.cfg.SellerMarketplace = config.SellerMarketplaceConfig{DBPath: e.smPath}
	e.srv.workAccountDeletions(ctx, e.srv.store.(accountDeletionStore))
	if offers(earlier) != 0 || offers(now) != 1 || offers(refused) != 1 {
		t.Fatalf("after the first run: deleted %d, live %d, refused by billing %d", offers(earlier), offers(now), offers(refused))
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
	finish(later)
	if err := e.srv.CloseDeletedSellers(ctx, e.sm); err != nil || offers(later) != 0 || offers(kept) != 1 || offers(refused) != 1 {
		t.Fatalf("before a new start: %v, left %d, other seller %d, refused by billing %d", err, offers(later), offers(kept), offers(refused))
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

// Removed rows must leave the main file, not only the queries, and a broken file
// must not stop an owner or staff from looking an account up.
func TestRetiredSellerDatabaseFile(t *testing.T) {
	e := newDeletionEnv(t)
	ctx := context.Background()
	path := e.cfg.RetiredSellerDBPath()
	store, err := sellermarket.OpenStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	const wallet = "0x52908400098527886E0F7030069857D2E4169EE7"
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO seller_api_keys (id, seller_account_id, key_hash, key_prefix, wallet_address, label, status, created_at) VALUES ('k1', ?, 'h1', 'ml_seller_', ?, '', 'active', 'x')`, deletionTestAccount, wallet); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || !bytes.Contains(raw, []byte(wallet)) {
		t.Fatalf("the wallet must be in the file first: %v", err)
	}
	if code, out := e.delete(t, deletionTestAccount); code != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("delete: %d %v", code, out)
	}
	if raw, err := os.ReadFile(path); err != nil || bytes.Contains(raw, []byte(wallet)) {
		t.Fatalf("the wallet is still in the file: %v", err)
	}

	if err := os.WriteFile(path, []byte("not a database, but long enough to be read as a broken one"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.addAccount(t, "acct_evm", auth.WalletAuthChainEVM, strings.ToLower(wallet), "")
	e.key, _ = issueKey(t, e.store, e.cfg, "acct_evm")
	if rec := doWalletJSON(t, e.h, http.MethodGet, "/v1/account/deletion", e.key, ""); rec.Code != http.StatusOK {
		t.Fatalf("preview with a broken file: %d %s", rec.Code, rec.Body)
	}
	if found := e.lookup(t, "acct_evm"); len(found) != 1 {
		t.Fatalf("lookup with a broken file: %v", found)
	}
	if code, out := e.delete(t, "acct_evm"); code != http.StatusOK || out["status"] != "in_progress" {
		t.Fatalf("a deletion must wait for the clean-up: %d %v", code, out)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if code, out := e.delete(t, "acct_evm"); code != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("after the file was removed: %d %v", code, out)
	}
}
