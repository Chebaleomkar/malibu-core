package router

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/notifications"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

func (e *deletionEnv) post(t *testing.T, path, body string) (int, map[string]any) {
	t.Helper()
	rec := doWalletJSON(t, e.h, http.MethodPost, path, e.key, body)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (e *deletionEnv) ticket(t *testing.T) string {
	t.Helper()
	back := oauthActionTo(t, e.h, "delete_account", testReturnTo)
	v, _ := url.ParseQuery(back.Fragment)
	if back.RawQuery != "" || !strings.HasPrefix(v.Get("delete_ticket"), deletionTicketPrefix) || len(v) != 1 {
		t.Fatalf("a deletion sign-in must return only a ticket: %s", back)
	}
	return v.Get("delete_ticket")
}

func (e *deletionEnv) deleteSelf(t *testing.T, ticket string) (int, map[string]any) {
	t.Helper()
	return e.post(t, accountDeletionPath, fmt.Sprintf(`{"confirm":"DELETE","ticket":%q,"shown":{"unspent_balance":"4.50"}}`, ticket))
}

func (e *deletionEnv) alive(t *testing.T, why string) {
	t.Helper()
	if n := e.count(t, `SELECT COUNT(*) FROM accounts WHERE status = 'active' AND account_id = ?`, deletionTestAccount); n != 1 || e.closes != 0 {
		t.Fatalf("%s must leave the account untouched", why)
	}
}

// expireHolds runs the hold part of one worker pass at the given time.
func (e *deletionEnv) expireHolds(at time.Time) {
	srv := New(e.cfg, e.store, nil, WithNow(func() time.Time { return at }), WithHTTPClient(e.client))
	defer srv.StopBackgroundLoops()
	srv.expireSignInHolds(context.Background())
}

func TestSelfDeletionHoldsFreeOffers(t *testing.T) {
	e := newDeletionEnv(t)
	// Another person's older account that shares the address keeps its quota.
	e.addAccount(t, "acct_older", "google", "goog-1", "owner@example.com")
	if _, err := e.db.Exec(`UPDATE accounts SET created_at = '2020-01-01T00:00:00Z' WHERE account_id = 'acct_older'`); err != nil {
		t.Fatal(err)
	}
	rec := doWalletJSON(t, e.h, http.MethodGet, accountDeletionPath, e.key, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"unspent_balance":"4.50"`) || !strings.Contains(rec.Body.String(), `"sign_in_methods":["github"]`) {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body.String())
	}
	if code, out := e.deleteSelf(t, ""); code != http.StatusForbidden || errCode(out) != "deletion_sign_in_required" {
		t.Fatalf("an API key alone must not delete: %d %v", code, out)
	}
	ticket := e.ticket(t)
	if code, out := e.post(t, accountDeletionPath, fmt.Sprintf(`{"confirm":"delete","ticket":%q}`, ticket)); code != http.StatusBadRequest || errCode(out) != "deletion_not_confirmed" {
		t.Fatalf("unconfirmed: %d %v", code, out)
	}
	e.alive(t, "an unconfirmed request")
	if code, out := e.deleteSelf(t, ticket); code != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("delete: %d %v", code, out)
	}
	if code, out := e.deleteSelf(t, ticket); code != http.StatusForbidden || errCode(out) != "account_deleted" {
		t.Fatalf("the key must stop working and say why: %d %v", code, out)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM audit_events WHERE event_type = 'account_deletion_requested' AND actor = account_id AND account_id = ?`, deletionTestAccount); n != 1 {
		t.Fatal("the audit event must name the owner as the actor")
	}
	if n := e.count(t, `SELECT COUNT(*) FROM deleted_sign_in_holds WHERE sign_in_hash LIKE '%gh-1%' OR sign_in_hash LIKE '%owner%'`); n != 0 {
		t.Fatal("the hold must not store the sign-in itself")
	}

	// The same person opens a new account, without a new free quota or promos.
	if back := oauthActionTo(t, e.h, "", testReturnTo); back.Query().Get("handoff") == "" {
		t.Fatalf("a deleted sign-in must be able to join again: %s", back)
	}
	var newID, class string
	if err := e.db.QueryRow(`SELECT a.account_id, a.quota_class FROM accounts a JOIN account_identities i USING (account_id) WHERE i.provider_user_id = 'gh-1'`).Scan(&newID, &class); err != nil {
		t.Fatal(err)
	}
	if newID == deletionTestAccount || class != "prepaid" {
		t.Fatalf("new account %s class %s, want another account without free quota", newID, class)
	}
	srv := New(e.cfg, e.store, nil, WithNow(fixedNow), WithHTTPClient(e.client))
	defer srv.StopBackgroundLoops()
	ctx := context.Background()
	// Coming back with another sign-in on the same address is held as well.
	e.addAccount(t, "acct_byemail", "email", "owner@example.com", "owner@example.com")
	if held, err := srv.applySignInHold(ctx, "acct_byemail", "email", "owner@example.com", "Owner@example.com"); err != nil || !held {
		t.Fatalf("same address, other sign-in: held=%v err=%v", held, err)
	}
	if held, err := srv.applySignInHold(ctx, "acct_older", "google", "goog-1", "owner@example.com"); err != nil || held {
		t.Fatalf("an account older than the deletion: held=%v err=%v", held, err)
	}
	e.key, _ = issueKey(t, e.store, e.cfg, newID)
	for path, body := range map[string]string{
		"/v1/promos/validate":          `{"code":"SAVE20"}`,
		"/v1/plans/unlimited/checkout": `{"promo_code":"SAVE20"}`,
		"/v1/affiliate/attribute":      `{"code":"FRIEND"}`,
	} {
		if code, out := e.post(t, path, body); code != http.StatusForbidden || errCode(out) != "promo_sign_in_held" {
			t.Fatalf("%s during the hold: %d %v", path, code, out)
		}
	}

	e.expireHolds(fixedNow().Add(29 * 24 * time.Hour))
	if n := e.count(t, `SELECT COUNT(*) FROM accounts WHERE quota_class = 'prepaid' AND account_id IN (?, 'acct_byemail')`, newID); n != 2 {
		t.Fatal("the hold ended early")
	}
	e.expireHolds(fixedNow().Add(31 * 24 * time.Hour))
	if n := e.count(t, `SELECT COUNT(*) FROM accounts WHERE quota_class = 'default' AND account_id IN (?, 'acct_byemail', 'acct_older')`, newID); n != 3 {
		t.Fatal("free quota must return after the hold")
	}
	if n := e.count(t, `SELECT (SELECT COUNT(*) FROM deleted_sign_in_holds) + (SELECT COUNT(*) FROM sign_in_hold_accounts)`); n != 0 {
		t.Fatal("the hold must be removed when it ends")
	}
}

func TestSelfDeletionRefusals(t *testing.T) {
	e := newDeletionEnv(t)
	// Another account's sign-in is no proof for this one.
	e.addAccount(t, "acct_other", "github", "gh-2", "")
	e.identity.identity.ProviderUserID = "gh-2"
	if code, out := e.deleteSelf(t, e.ticket(t)); code != http.StatusForbidden || errCode(out) != "deletion_sign_in_required" {
		t.Fatalf("foreign ticket: %d %v", code, out)
	}
	e.alive(t, "a foreign ticket")

	// An unknown sign-in must not open an account just to delete it.
	e.identity.identity.ProviderUserID = "gh-unknown"
	before := e.count(t, `SELECT COUNT(*) FROM accounts`)
	if back := oauthActionTo(t, e.h, "delete_account", testReturnTo); back.Query().Get("error") != "deletion_account_not_found" {
		t.Fatalf("unknown sign-in: %s", back)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM accounts`); n != before {
		t.Fatal("a deletion sign-in created an account")
	}

	e.identity.identity.ProviderUserID = "gh-1"
	ticket := e.ticket(t)
	for _, tc := range []struct {
		preview, code string
		status        int
	}{
		{`{"blockers":["seller_earnings_unpaid"]}`, "account_deletion_blocked", http.StatusConflict},
		{`{"blockers":[],"amount_owed":"1.20"}`, "account_deletion_blocked", http.StatusConflict},
		{`{"error":{"code":"account_closure_unavailable"}}`, "account_deletion_unavailable", http.StatusServiceUnavailable},
	} {
		e.preview = tc.preview
		if code, out := e.deleteSelf(t, ticket); code != tc.status || errCode(out) != tc.code {
			t.Fatalf("%s: %d %v", tc.preview, code, out)
		}
		e.alive(t, tc.preview)
	}

	// Referral earnings are given up only up to the amount the owner saw.
	e.preview = `{"affiliate_unpaid":"3.20","blockers":["affiliate_earnings_unpaid"]}`
	waive := func(amount string) (int, map[string]any) {
		return e.post(t, accountDeletionPath, fmt.Sprintf(`{"confirm":"DELETE","ticket":%q,"waive_referral_earnings":%q}`, ticket, amount))
	}
	for _, amount := range []string{"", "3.19", "all"} {
		if code, out := waive(amount); code != http.StatusConflict || errCode(out) != "account_deletion_blocked" {
			t.Fatalf("waiver %q: %d %v", amount, code, out)
		}
	}
	e.alive(t, "a smaller waiver")
	if code, out := waive("3.20"); code != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("waiver: %d %v", code, out)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM audit_events WHERE event_type = 'account_deletion_requested' AND json_extract(payload_json, '$.waived_referral_earnings') = '3.20'`); n != 1 {
		t.Fatal("the waived amount must be recorded")
	}

	// An account whose only proof is its key goes through support.
	e.preview = `{"blockers":[]}`
	e.key = createAccountAndKey(t, e.store, e.cfg, "acct_inst_keyonly")
	rec := doWalletJSON(t, e.h, http.MethodGet, accountDeletionPath, e.key, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), deletionBlockerNoSignIn) {
		t.Fatalf("key-only account: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSelfDeletionWalletProof(t *testing.T) {
	e := newDeletionEnv(t)
	priv, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr, _ := signRouterEVMMessage(t, priv, "x")
	e.addAccount(t, "acct_wallet", "evm", addr, "")
	walletKey, _ := issueKey(t, e.store, e.cfg, "acct_wallet")
	challenge := func(path string) (string, string) {
		t.Helper()
		code, out := e.post(t, path, fmt.Sprintf(`{"chain":"evm","address":%q}`, addr))
		if code != http.StatusOK {
			t.Fatalf("%s: %d %v", path, code, out)
		}
		return out["nonce"].(string), out["message"].(string)
	}
	verify := func(path, nonce, message string) (int, map[string]any) {
		t.Helper()
		_, sig := signRouterEVMMessage(t, priv, message)
		return e.post(t, path, fmt.Sprintf(`{"chain":"evm","address":%q,"nonce":%q,"signature":%q}`, addr, nonce, sig))
	}

	if code, out := e.post(t, accountDeletionWalletChallengePath, fmt.Sprintf(`{"chain":"evm","address":%q}`, addr)); code != http.StatusForbidden || errCode(out) != "deletion_wallet_mismatch" {
		t.Fatalf("a wallet of another account: %d %v", code, out)
	}
	e.key = walletKey
	// A sign-in signature cannot delete, and a deletion signature cannot sign in.
	nonce, msg := challenge("/v1/auth/wallet/challenge")
	if code, out := verify(accountDeletionWalletVerifyPath, nonce, msg); code != http.StatusUnauthorized {
		t.Fatalf("sign-in signature used to delete: %d %v", code, out)
	}
	nonce, msg = challenge(accountDeletionWalletChallengePath)
	if !strings.Contains(msg, "permanently deleted") {
		t.Fatalf("the signed message must state the deletion: %s", msg)
	}
	if code, out := verify("/v1/auth/wallet/verify", nonce, msg); code != http.StatusUnauthorized {
		t.Fatalf("deletion signature used to sign in: %d %v", code, out)
	}
	code, out := verify(accountDeletionWalletVerifyPath, nonce, msg)
	if code != http.StatusOK {
		t.Fatalf("verify: %d %v", code, out)
	}
	if again, _ := verify(accountDeletionWalletVerifyPath, nonce, msg); again != http.StatusUnauthorized {
		t.Fatalf("a challenge is single-use: %d", again)
	}
	if code, out := e.deleteSelf(t, out["ticket"].(string)); code != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("delete: %d %v", code, out)
	}
}

type captureSender struct{ last notifications.Message }

func (c *captureSender) Send(_ context.Context, m notifications.Message) (string, error) {
	c.last = m
	return "id", nil
}

func TestSelfDeletionEmailProof(t *testing.T) {
	e := newDeletionEnv(t)
	sender := &captureSender{}
	cfg := e.cfg
	cfg.Auth.EmailOTPAuthEnabled = true
	srv := New(cfg, e.store, nil, WithNow(fixedNow), WithHTTPClient(e.client), WithEmailAuthSender(sender))
	t.Cleanup(srv.StopBackgroundLoops)
	e.h = srv.Handler()
	e.addAccount(t, "acct_mail", "email", "person@gmail.com", "person@gmail.com")
	e.addAccount(t, "acct_relay", "apple", "sub-1", "abc@privaterelay.appleid.com")

	// GitHub accounts prove themselves at GitHub, and relay addresses go to support.
	if code, out := e.post(t, accountDeletionEmailStartPath, `{}`); code != http.StatusForbidden || errCode(out) != "deletion_sign_in_required" {
		t.Fatalf("no address: %d %v", code, out)
	}
	e.key, _ = issueKey(t, e.store, e.cfg, "acct_relay")
	if rec := doWalletJSON(t, e.h, http.MethodGet, accountDeletionPath, e.key, ""); !strings.Contains(rec.Body.String(), deletionBlockerNoSignIn) {
		t.Fatalf("relay address: %s", rec.Body.String())
	}

	e.key, _ = issueKey(t, e.store, e.cfg, "acct_mail")
	if rec := doWalletJSON(t, e.h, http.MethodGet, accountDeletionPath, e.key, ""); !strings.Contains(rec.Body.String(), `"email_hint":"p***@gmail.com"`) || strings.Contains(rec.Body.String(), "person@") {
		t.Fatalf("an API key must not reveal the whole address: %s", rec.Body.String())
	}
	if code, _ := e.post(t, accountDeletionEmailStartPath, `{"email":"thief@example.com"}`); code != http.StatusBadRequest {
		t.Fatalf("the caller must not choose the address: %d", code)
	}
	start := func(path, body string) (string, string) {
		t.Helper()
		code, out := e.post(t, path, body)
		if code != http.StatusOK || sender.last.To != "person@gmail.com" {
			t.Fatalf("%s: %d %v to %q", path, code, out, sender.last.To)
		}
		return out["challenge_id"].(string), regexp.MustCompile(`\d{6}`).FindString(sender.last.Text)
	}
	// Neither code can be used as the other.
	id, mailed := start("/v1/auth/email/start", `{"email":"person@gmail.com"}`)
	if code, out := e.post(t, accountDeletionEmailVerifyPath, fmt.Sprintf(`{"challenge_id":%q,"code":%q}`, id, mailed)); code != http.StatusUnauthorized {
		t.Fatalf("sign-in code used to delete: %d %v", code, out)
	}
	id, mailed = start(accountDeletionEmailStartPath, `{}`)
	if code, out := e.post(t, "/v1/auth/email/verify", fmt.Sprintf(`{"challenge_id":%q,"email":"person@gmail.com","code":%q}`, id, mailed)); code != http.StatusUnauthorized {
		t.Fatalf("deletion code used to sign in: %d %v", code, out)
	}
	oldID, oldCode := id, mailed
	id, mailed = start(accountDeletionEmailStartPath, `{}`)
	if code, _ := e.post(t, accountDeletionEmailVerifyPath, fmt.Sprintf(`{"challenge_id":%q,"code":%q}`, oldID, oldCode)); code != http.StatusUnauthorized {
		t.Fatalf("a new code must cancel the earlier one: %d", code)
	}
	id, mailed = start(accountDeletionEmailStartPath, `{}`)
	if code, out := e.post(t, accountDeletionEmailStartPath, `{}`); code != http.StatusTooManyRequests || errCode(out) != "email_auth_rate_limited" {
		t.Fatalf("a fourth code within the hour: %d %v", code, out)
	}
	if code, out := e.post(t, "/v1/auth/email/start", `{"email":"person@gmail.com"}`); code != http.StatusOK {
		t.Fatalf("deletion codes must leave a sign-in code: %d %v", code, out)
	}
	e.key, _ = issueKey(t, e.store, e.cfg, "acct_mail") // the request limit is per key
	body := fmt.Sprintf(`{"challenge_id":%q,"code":%q}`, id, mailed)
	wrong := "000000"
	if mailed == wrong {
		wrong = "000001"
	}
	if code, _ := e.post(t, accountDeletionEmailVerifyPath, fmt.Sprintf(`{"challenge_id":%q,"code":%q}`, id, wrong)); code != http.StatusUnauthorized {
		t.Fatalf("wrong code: %d", code)
	}
	code, out := e.post(t, accountDeletionEmailVerifyPath, body)
	if code != http.StatusOK {
		t.Fatalf("verify: %d %v", code, out)
	}
	if again, _ := e.post(t, accountDeletionEmailVerifyPath, body); again != http.StatusUnauthorized {
		t.Fatalf("a code is single-use: %d", again)
	}
	if code, out := e.deleteSelf(t, out["ticket"].(string)); code != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("delete: %d %v", code, out)
	}
}

// A revoked key must not look like a deleted account.
func TestSelfDeletionWithRevokedKey(t *testing.T) {
	e := newDeletionEnv(t)
	ticket := e.ticket(t)
	if _, err := e.db.Exec(`UPDATE api_keys SET status = 'revoked', revoked_at = ? WHERE account_id = ?`, fixedNow().Format(time.RFC3339), deletionTestAccount); err != nil {
		t.Fatal(err)
	}
	if code, out := e.deleteSelf(t, ticket); code != http.StatusForbidden || errCode(out) != "api_key_revoked" {
		t.Fatalf("revoked key: %d %v", code, out)
	}
	e.alive(t, "a revoked key")
}

func TestSelfDeletionRefusesMoreThanShown(t *testing.T) {
	e := newDeletionEnv(t)
	ticket := e.ticket(t)
	for _, preview := range []string{
		`{"unspent_balance":"504.50","blockers":[]}`,
		`{"unspent_balance":"4.50","promo_credit":"1.00","blockers":[]}`,
		`{"unspent_balance":"4.50","subscription_active":true,"blockers":[]}`,
	} {
		e.preview = preview
		if code, out := e.deleteSelf(t, ticket); code != http.StatusConflict || errCode(out) != "account_deletion_changed" {
			t.Fatalf("%s: %d %v", preview, code, out)
		}
		e.alive(t, preview)
	}
	// Spending some of it meanwhile is fine, and the ticket is still good.
	e.preview = `{"unspent_balance":"4.10","blockers":[]}`
	if code, out := e.deleteSelf(t, ticket); code != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("delete: %d %v", code, out)
	}
}

// Billing may refuse after the account is shut. Staff must hear of it once,
// and the owner must not be told that all is well.
func TestSelfDeletionBlockedByBillingReachesSupport(t *testing.T) {
	e := newDeletionEnv(t)
	e.closeStatus = http.StatusConflict
	ticket := e.ticket(t)
	if code, out := e.deleteSelf(t, ticket); code != http.StatusOK || out["status"] != "needs_support" {
		t.Fatalf("delete: %d %v", code, out)
	}
	if code, out := e.deleteSelf(t, ticket); code != http.StatusForbidden || errCode(out) != "account_deletion_needs_support" {
		t.Fatalf("repeat: %d %v", code, out)
	}
	e.work(t, fixedNow().Add(24*time.Hour))
	tickets := `SELECT COUNT(*) FROM support_tickets WHERE account_id = ? AND priority = 'urgent' AND handler_mode = 'human_only'`
	if n := e.count(t, tickets, deletionTestAccount); n != 1 {
		t.Fatalf("support tickets: %d, want 1", n)
	}
	e.closeStatus = http.StatusOK
	e.work(t, fixedNow().Add(72*time.Hour))
	if n := e.count(t, tickets, deletionTestAccount); n != 0 {
		t.Fatal("the ticket must go once the deletion finishes")
	}
}

// Staff deletions hold the sign-ins too, and every sign-in that can come back
// is held.
func TestDeletionHoldsEverySignIn(t *testing.T) {
	e := newDeletionEnv(t)
	srv := New(e.cfg, e.store, nil, WithNow(fixedNow), WithHTTPClient(e.client))
	defer srv.StopBackgroundLoops()
	for _, provider := range recoverableLoginProviders {
		old, fresh, user := "acct_old_"+provider, "acct_new_"+provider, "user-"+provider
		e.addAccount(t, old, provider, user, "")
		if code, out := e.delete(t, old); code != http.StatusOK || out["status"] != "deleted" {
			t.Fatalf("%s: %d %v", provider, code, out)
		}
		e.addAccount(t, fresh, provider, user, "")
		// A sign-in that waited for the deletion looks a moment older.
		if _, err := e.db.Exec(`UPDATE accounts SET created_at = ? WHERE account_id = ?`, fixedNow().Add(-2*time.Second).UTC().Format(time.RFC3339), fresh); err != nil {
			t.Fatal(err)
		}
		if held, err := srv.applySignInHold(context.Background(), fresh, provider, user, ""); err != nil || !held {
			t.Fatalf("%s: held=%v err=%v", provider, held, err)
		}
	}
}

func TestSelfDeletionTicketExpires(t *testing.T) {
	e := newDeletionEnv(t)
	ticket := e.ticket(t)
	hash, _ := deletionTicketHash(ticket)
	if err := e.store.CheckDeletionTicket(context.Background(), hash, deletionTestAccount, fixedNow().Add(deletionTicketTTL)); err == nil {
		t.Fatal("a ticket must expire")
	}
	if n := e.count(t, `SELECT COUNT(*) FROM account_deletion_tickets WHERE ticket_hash = ?`, ticket); n != 0 {
		t.Fatal("only the hash of a ticket is stored")
	}
	cfg := e.cfg
	cfg.Auth.OAuth.ReturnToAllowlist = append([]string{"malibu://auth"}, cfg.Auth.OAuth.ReturnToAllowlist...)
	srv := New(cfg, e.store, e.identity, WithNow(fixedNow), WithHTTPClient(e.client))
	defer srv.StopBackgroundLoops()
	rec := doWalletJSON(t, srv.Handler(), http.MethodGet, "/auth/github/start?action=delete_account&return_to="+url.QueryEscape("malibu://auth")+
		"&redirect_uri="+url.QueryEscape("https://api.malibu.tech/auth/github/callback"), "", "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "oauth_return_to_not_allowed") {
		t.Fatalf("an app link must not receive a deletion ticket: %d %s", rec.Code, rec.Body.String())
	}
}
