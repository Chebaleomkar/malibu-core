package plansapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/rs/zerolog"
)

func TestUnlimitedLongWaits(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled, cfg.TrialEnabled, cfg.RevocationEnabled = true, true, true
	store.SetUnlimitedPlanConfig(cfg)
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	subscribe := func(acct string) {
		t.Helper()
		if _, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{EventID: "evt_" + acct, EventType: "t", PaymentIntentID: "pi_" + acct, AccountID: acct, StripeCustomerID: "cus_" + acct, AmountCredits: 58_000_000}, start); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SubscribeUnlimitedAgents(ctx, acct, 1, "k1", start); err != nil {
			t.Fatal(err)
		}
	}
	for _, acct := range []string{"acct_long", "acct_long2", "acct_short", "acct_overflow", "acct_old", "acct_revoked"} {
		subscribe(acct)
	}
	if _, err := store.SetUnlimitedBusySettings(ctx, "acct_overflow", billing.UnlimitedBusyPaygOverflow, true, start); err != nil {
		t.Fatal(err)
	}
	// Busy-slot overflow alone does not skip the slow lane.
	if _, err := store.SetUnlimitedBusySettings(ctx, "acct_long2", billing.UnlimitedBusyPaygOverflow, false, start); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RevokeUnlimited(ctx, billing.RevokeUnlimitedInput{AccountID: "acct_revoked", Reason: billing.UnlimitedRevokeReasonOperatorConvertPAYG, RestoreCredits: true, IdempotencyKey: "r1"}, start.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// One $1 trial, bought by card.
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, billing.UnlimitedInvoiceInput{InvoiceID: "in_trial", SubscriptionID: "sub_trial", AccountID: "acct_trial", CustomerID: "cus_trial", PaymentIntentID: "pi_trial", CardFingerprint: "fp_trial", AmountCents: billing.UnlimitedTrialFeeCents, Agents: 1, SubStatus: "trialing", CheckoutMode: "trial", PeriodStartMs: start.UnixMilli(), PeriodEndMs: start.Add(24 * time.Hour).UnixMilli()}, start); err != nil {
		t.Fatal(err)
	}
	if st, err := store.GetUnlimitedStatus(ctx, "acct_trial", start.Add(time.Hour)); err != nil || !st.Active {
		t.Fatalf("trial not active: %+v err=%v", st, err)
	}

	now := start.Add(10 * time.Hour)
	for acct, wait := range map[string]time.Duration{"acct_long": 5 * time.Minute, "acct_long2": time.Hour, "acct_short": 5*time.Minute - time.Millisecond, "acct_overflow": time.Hour, "acct_revoked": time.Hour, "acct_trial": time.Hour, "acct_payg": time.Hour} {
		if err := store.RecordUnlimitedPacedRefusal(ctx, acct, wait.Milliseconds(), now.Add(-30*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RecordUnlimitedPacedRefusal(ctx, "acct_old", time.Hour.Milliseconds(), now.Add(-5*time.Hour)); err != nil {
		t.Fatal(err)
	}

	h := NewUnlimitedLongWaitHandler(UnlimitedNudgeDeps{GatewayServiceToken: "tok", Store: store, Logger: zerolog.Nop(), Now: func() time.Time { return now }})
	do := func(method, query, bearer string) (int, []billing.UnlimitedLongWait) {
		req := httptest.NewRequest(method, UnlimitedLongWaitsPath+query, nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var out struct {
			Waits []billing.UnlimitedLongWait `json:"waits"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out.Waits
	}
	if code, _ := do(http.MethodGet, "", "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", code)
	}
	if code, _ := do(http.MethodPost, "", "tok"); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", code)
	}
	for _, q := range []string{"?within_minutes=0", "?within_minutes=1441", "?limit=0", "?limit=501", "?after_id=-1"} {
		if code, _ := do(http.MethodGet, q, "tok"); code != http.StatusBadRequest {
			t.Errorf("%s: %d", q, code)
		}
	}
	code, got := do(http.MethodGet, "", "tok")
	if code != http.StatusOK || len(got) != 2 || got[0].AccountID != "acct_long" || got[1].AccountID != "acct_long2" || got[0].LastWaitUTC != "2026-12-01T21:30:00Z" {
		t.Fatalf("long waits: %d %+v", code, got)
	}
	if _, page := do(http.MethodGet, "?limit=1", "tok"); len(page) != 1 || page[0] != got[0] {
		t.Fatalf("first page: %+v", page)
	}
	if _, page := do(http.MethodGet, fmt.Sprintf("?limit=1&after_id=%d", got[0].ID), "tok"); len(page) != 1 || page[0] != got[1] {
		t.Fatalf("second page: %+v", page)
	}
	if _, wide := do(http.MethodGet, "?within_minutes=360", "tok"); len(wide) != 3 {
		t.Fatalf("wider window: %+v", wide)
	}
	// The plan has ended.
	now = start.Add(31 * 24 * time.Hour)
	if err := store.RecordUnlimitedPacedRefusal(ctx, "acct_long", time.Hour.Milliseconds(), now); err != nil {
		t.Fatal(err)
	}
	if _, ended := do(http.MethodGet, "", "tok"); len(ended) != 0 {
		t.Fatalf("ended plan: %+v", ended)
	}
}
