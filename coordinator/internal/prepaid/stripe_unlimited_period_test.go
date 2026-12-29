package prepaid

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/rs/zerolog"
)

func postPeriodCheckout(svc *Service, account, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, Prefix+"stripe/checkout", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, account)
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	return rec
}

func periodSessionEvent(account, pi string, cents int64, seats string) map[string]any {
	return map[string]any{
		"id": "cs_" + pi, "mode": "payment", "customer": "cus_" + account, "payment_intent": pi,
		"payment_status": "paid", "currency": "usd", "amount_total": cents,
		"metadata": map[string]any{"account_id": account, "source": "checkout", "product": stripeTopUpProduct,
			stripePlanMetadataKey: "unlimited", stripePlanSeatsMetadataKey: seats},
	}
}

func TestUnlimitedPeriodWalletPayment(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()

	rec := postPeriodCheckout(svc, "acct_w", `{"plan":"unlimited","wallet":"wechat_pay","seats":2}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("checkout: %d %s", rec.Code, rec.Body)
	}
	form := fake.forms["POST /v1/checkout/sessions"][0]
	for k, want := range map[string]string{
		"mode":                                         "payment",
		"line_items[0][price_data][unit_amount]":       "5800",
		"allowed_payment_method_types[0]":              "wechat_pay",
		"allowed_payment_method_types[1]":              "alipay",
		"payment_method_options[wechat_pay][client]":   "web",
		"metadata[activate_plan]":                      "unlimited",
		"payment_intent_data[metadata][activate_plan]": "unlimited",
		"payment_intent_data[metadata][plan_seats]":    "2",
		"success_url":                                  "https://malibu.tech/console/balance/?plan=unlimited&checkout=success&payment=wallet",
	} {
		if got := form.Get(k); got != want {
			t.Errorf("form %s = %q, want %q", k, got, want)
		}
	}

	// Both events of one payment, each sent twice, buy one period.
	pi := map[string]any{"id": "pi_w", "customer": "cus_acct_w", "currency": "usd", "amount_received": 5800,
		"metadata": periodSessionEvent("acct_w", "pi_w", 5800, "2")["metadata"]}
	for range 2 {
		if rec := postStripeEvent(t, svc, *now, "evt_pi", "payment_intent.succeeded", pi); rec.Code != http.StatusOK {
			t.Fatalf("pi event: %d %s", rec.Code, rec.Body)
		}
		if rec := postStripeEvent(t, svc, *now, "evt_cs", "checkout.session.completed", periodSessionEvent("acct_w", "pi_w", 5800, "2")); rec.Code != http.StatusOK {
			t.Fatalf("session event: %d %s", rec.Code, rec.Body)
		}
	}
	st, err := store.GetUnlimitedStatus(ctx, "acct_w", *now)
	if err != nil || !st.Active || st.Agents != 2 {
		t.Fatalf("status %+v err=%v", st, err)
	}
	if want := now.Add(billing.PlanDuration).Format("2006-01-02"); !strings.HasPrefix(st.PaidThroughUTC, want) {
		t.Fatalf("paid through %s, want %s", st.PaidThroughUTC, want)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_w")
	if err != nil || bal.RawUSDCAvailable() != 0 {
		t.Fatalf("balance left %d err=%v", bal.RawUSDCAvailable(), err)
	}

	// Too early to renew; within the last 7 days one more payment adds 30 days.
	if rec := postPeriodCheckout(svc, "acct_w", `{"plan":"unlimited","wallet":"alipay"}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "plan_already_active") {
		t.Fatalf("early renewal: %d %s", rec.Code, rec.Body)
	}
	*now = now.Add(26 * 24 * time.Hour)
	rec = postPeriodCheckout(svc, "acct_w", `{"plan":"unlimited","wallet":"wechat_pay"}`)
	var out struct {
		Seats int `json:"seats"`
	}
	if _ = json.Unmarshal(rec.Body.Bytes(), &out); rec.Code != http.StatusCreated || out.Seats != 2 {
		t.Fatalf("renewal checkout: %d %s", rec.Code, rec.Body)
	}
	postStripeEvent(t, svc, *now, "evt_cs2", "checkout.session.completed", periodSessionEvent("acct_w", "pi_w2", 5800, "2"))
	st, _ = store.GetUnlimitedStatus(ctx, "acct_w", *now)
	if want := now.Add(34 * 24 * time.Hour).Format("2006-01-02"); !strings.HasPrefix(st.PaidThroughUTC, want) {
		t.Fatalf("renewed through %s, want %s", st.PaidThroughUTC, want)
	}
}

// Local pricing opens in CNY for a buyer in China, where Alipay is missing.
func TestUnlimitedPeriodAlipayStaysInUSD(t *testing.T) {
	svc, _, fake, _ := newUnlimitedTestService(t)
	if rec := postPeriodCheckout(svc, "acct_a", `{"plan":"unlimited","wallet":"alipay"}`); rec.Code != http.StatusCreated {
		t.Fatalf("checkout: %d %s", rec.Code, rec.Body)
	}
	form := fake.forms["POST /v1/checkout/sessions"][0]
	if form.Get("adaptive_pricing[enabled]") != "false" || form.Get("allowed_payment_method_types[0]") != "alipay" ||
		form.Has("allowed_payment_method_types[1]") || form.Has("payment_method_options[wechat_pay][client]") {
		t.Fatalf("form %v", form)
	}
}

func TestUnlimitedPeriodPaymentThatCannotActivateStaysOnBalance(t *testing.T) {
	svc, store, _, now := newUnlimitedTestService(t)
	for name, ev := range map[string]map[string]any{
		"acct_short": periodSessionEvent("acct_short", "pi_short", 2900, "2"),
		"acct_bad":   periodSessionEvent("acct_bad", "pi_bad", 2900, "x"),
	} {
		if rec := postStripeEvent(t, svc, *now, "evt_"+name, "checkout.session.completed", ev); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
		bal, err := store.PrepaidBalanceFor(context.Background(), name)
		if err != nil || bal.RawUSDCAvailable() != 29_000_000 {
			t.Fatalf("%s balance %d err=%v", name, bal.RawUSDCAvailable(), err)
		}
	}
	// A plan bought between checkout and payment: the second payment is kept.
	postStripeEvent(t, svc, *now, "evt_a", "checkout.session.completed", periodSessionEvent("acct_two", "pi_a", 2900, "1"))
	postStripeEvent(t, svc, *now, "evt_b", "checkout.session.completed", periodSessionEvent("acct_two", "pi_b", 2900, "1"))
	bal, _ := store.PrepaidBalanceFor(context.Background(), "acct_two")
	if bal.RawUSDCAvailable() != 29_000_000 {
		t.Fatalf("second payment: balance %d", bal.RawUSDCAvailable())
	}
}

func TestUnlimitedPeriodRefundEndsThePlan(t *testing.T) {
	svc, store, _, now := newUnlimitedTestService(t)
	postStripeEvent(t, svc, *now, "evt_1", "checkout.session.completed", periodSessionEvent("acct_r", "pi_r", 2900, "1"))
	if rec := postStripeEvent(t, svc, *now, "evt_ref", "charge.refunded", map[string]any{"payment_intent": "pi_r", "currency": "usd", "amount_refunded": 2900}); rec.Code != http.StatusOK {
		t.Fatalf("refund: %d %s", rec.Code, rec.Body)
	}
	st, _ := store.GetUnlimitedStatus(context.Background(), "acct_r", *now)
	bal, _ := store.PrepaidBalanceFor(context.Background(), "acct_r")
	if st.Active || bal.StripeBlocked() || bal.RawUSDCAvailable() != 0 {
		t.Fatalf("after refund: active=%v blocked=%v balance=%d", st.Active, bal.StripeBlocked(), bal.RawUSDCAvailable())
	}
	// Neither the same event nor the other one of the payment brings it back,
	// even with new money on the balance.
	if _, err := store.CreditStripeDeposit(context.Background(), billing.StripeDepositInput{EventID: "evt_new", EventType: "t", PaymentIntentID: "pi_new", AccountID: "acct_r", StripeCustomerID: "cus_acct_r", AmountCredits: 29_000_000}, *now); err != nil {
		t.Fatal(err)
	}
	ev := periodSessionEvent("acct_r", "pi_r", 2900, "1")
	postStripeEvent(t, svc, *now, "evt_1", "checkout.session.completed", ev)
	postStripeEvent(t, svc, *now, "evt_2", "payment_intent.succeeded", map[string]any{"id": "pi_r", "customer": "cus_acct_r", "currency": "usd", "amount_received": 2900, "metadata": ev["metadata"]})
	if st, _ = store.GetUnlimitedStatus(context.Background(), "acct_r", *now); st.Active {
		t.Fatal("refunded plan came back")
	}
}

func TestUnlimitedPeriodCheckoutBodies(t *testing.T) {
	svc, store, _, now := newUnlimitedTestService(t)
	for _, body := range []string{
		`{"plan":"pro","wallet":"alipay"}`, `{"plan":"unlimited"}`, `{"plan":"unlimited","wallet":"card"}`, `{"amount_usd":25,"wallet":"alipay"}`, `{"plan":"unlimited","wallet":"alipay","amount_usd":1}`, `{"plan":"unlimited","wallet":"alipay","save_payment_method":true}`,
		`{"plan":"unlimited","wallet":"alipay","promo_code":"X1"}`, `{"amount_usd":25,"seats":2}`, `{"plan":"unlimited","wallet":"alipay","seats":-1}`, `{"plan":"unlimited","wallet":"alipay","seats":999}`,
	} {
		if rec := postPeriodCheckout(svc, "acct_b", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	// Failed cards pause card checkouts, not wallet payments.
	for i := range 4 {
		id := string(rune('a' + i))
		if _, err := store.BindStripeCustomer(context.Background(), "acct_b", "cus_acct_b", *now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecordCardPaymentFailure(context.Background(), billing.CardPaymentFailure{ChargeID: "ch_" + id, CustomerID: "cus_acct_b", At: *now}); err != nil {
			t.Fatal(err)
		}
	}
	if rec := postPeriodCheckout(svc, "acct_b", `{"amount_usd":25}`); rec.Code != http.StatusForbidden {
		t.Fatalf("card top-up during a pause: %d %s", rec.Code, rec.Body)
	}
	if rec := postPeriodCheckout(svc, "acct_b", `{"plan":"unlimited","wallet":"alipay"}`); rec.Code != http.StatusCreated {
		t.Fatalf("wallet payment during a pause: %d %s", rec.Code, rec.Body)
	}
}

func TestUnlimitedPeriodWalletSwitch(t *testing.T) {
	svc, store, _, now := newUnlimitedTestService(t)
	set := func(wallet, revocation bool) {
		cfg := config.DefaultUnlimitedPlanConfig()
		cfg.SalesEnabled, cfg.WalletEnabled, cfg.RevocationEnabled = true, wallet, revocation
		store.SetUnlimitedPlanConfig(cfg)
	}
	for _, on := range [][2]bool{{false, true}, {true, false}} {
		set(on[0], on[1])
		if rec := postPeriodCheckout(svc, "acct_s", `{"plan":"unlimited","wallet":"alipay"}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "mode_unavailable") {
			t.Fatalf("wallet=%v revocation=%v: %d %s", on[0], on[1], rec.Code, rec.Body)
		}
		if spec, err := store.UnlimitedPlanCatalogEntry(context.Background(), *now); err != nil || spec.WalletEnabled {
			t.Fatalf("catalog offers the wallet payment: %+v err=%v", spec, err)
		}
	}
	// A page opened before the switch went off is still honoured when paid.
	set(false, true)
	postStripeEvent(t, svc, *now, "evt_late", "checkout.session.completed", periodSessionEvent("acct_s", "pi_late", 2900, "1"))
	if st, err := store.GetUnlimitedStatus(context.Background(), "acct_s", *now); err != nil || !st.Active {
		t.Fatalf("paid period after switch off: %+v err=%v", st, err)
	}
}

// One Idempotency-Key names one wallet and seat count.
func TestUnlimitedPeriodIdempotencyKeyReuse(t *testing.T) {
	svc, _, _, _ := newUnlimitedTestService(t)
	post := func(body string) int {
		req := httptest.NewRequest(http.MethodPost, Prefix+"stripe/checkout", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer gw-secret")
		req.Header.Set(AccountIDHeader, "acct_k")
		req.Header.Set("Idempotency-Key", "key-0001")
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := post(`{"plan":"unlimited","wallet":"alipay"}`); code != http.StatusCreated {
		t.Fatalf("first: %d", code)
	}
	for _, body := range []string{`{"plan":"unlimited","wallet":"wechat_pay"}`, `{"plan":"unlimited","wallet":"alipay","seats":2}`, `{"amount_usd":29}`} {
		if code := post(body); code != http.StatusConflict {
			t.Errorf("%s: %d", body, code)
		}
	}
}

// The card pause closes card pages only; closing the account closes all.
func TestCloseOpenCheckoutsKeepsWalletPagesOnPause(t *testing.T) {
	svc, store, fake, _ := newPauseService(t)
	fake.page("cs_card", "cus_1", "acct_1", "payment", "open")
	fake.page("cs_wallet", "cus_1", "acct_1", "payment", "open")
	fake.pages["cs_wallet"].plan = "unlimited"
	for _, step := range []struct {
		cardsOnly bool
		wallet    string
	}{{true, "open"}, {false, "expired"}} {
		if err := svc.closeOpenCheckouts(context.Background(), store, "acct_1", "cus_1", step.cardsOnly); err != nil {
			t.Fatal(err)
		}
		if fake.pages["cs_card"].status != "expired" || fake.pages["cs_wallet"].status != step.wallet {
			t.Fatalf("cardsOnly=%v: card %s, wallet %s", step.cardsOnly, fake.pages["cs_card"].status, fake.pages["cs_wallet"].status)
		}
	}
}

// A payment that reaches a closed account goes back; one credited before the
// closure does not, however late or often its events come.
func TestPaymentToAClosedAccountIsRefunded(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	send := func(evt, account, pi string) int {
		return postStripeEvent(t, svc, *now, evt, "checkout.session.completed", periodSessionEvent(account, pi, 2900, "1")).Code
	}
	if code := send("evt_early", "acct_c", "pi_early"); code != http.StatusOK {
		t.Fatalf("early payment: %d", code)
	}
	*now = now.Add(time.Minute)
	if rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_c", ""); rec.Code != http.StatusOK {
		t.Fatalf("close: %d %s", rec.Code, rec.Body)
	}
	// The webhook clock may lag behind the closure it waited for.
	*now = now.Add(-time.Second)
	send("evt_early", "acct_c", "pi_early")
	send("evt_early_again", "acct_c", "pi_early")
	if len(fake.refunds) != 0 {
		t.Fatalf("a payment from before the closure was refunded: %v", fake.refunds)
	}

	// Stripe fails first, so the event must be retried; the retry refunds.
	fake.failRefunds = 1
	if code := send("evt_late", "acct_c", "pi_late"); code != http.StatusServiceUnavailable {
		t.Fatalf("failed refund: %d, want a retry", code)
	}
	if code := send("evt_late", "acct_c", "pi_late"); code != http.StatusOK || len(fake.refunds) != 1 || fake.refunds[0] != "pi_late" || fake.refundKey[0] != "closed-refund:pi_late" {
		t.Fatalf("retry: %d refunds=%v keys=%v", code, fake.refunds, fake.refundKey)
	}
	if rec := postStripeEvent(t, svc, *now, "evt_ref", "charge.refunded", map[string]any{"payment_intent": "pi_late", "currency": "usd", "amount_refunded": 2900}); rec.Code != http.StatusOK {
		t.Fatalf("refund event: %d %s", rec.Code, rec.Body)
	}
	if bal, err := store.PrepaidBalanceFor(ctx, "acct_c"); err != nil || bal.PaidCredits != bal.SpentCredits {
		t.Fatalf("balance %+v err=%v", bal, err)
	}
	if c, _, err := store.GetStripeCustomer(ctx, "acct_c"); err != nil || c.ClawbackOwedCredits != 0 {
		t.Fatalf("the refund must not leave a debt: %+v err=%v", c, err)
	}
	// A late second event of the refunded payment does nothing more.
	if code := send("evt_late_2", "acct_c", "pi_late"); code != http.StatusOK || len(fake.refunds) != 1 {
		t.Fatalf("after the refund: %d %v", code, fake.refunds)
	}
}

// Payments that no webhook gave back: the daily sweep tries again, and names
// to staff what it cannot return.
func TestLatePaymentsAreRetriedAndReported(t *testing.T) {
	store, db := openTestBillingStoreDB(t)
	svc, fake, now := newUnlimitedTestServiceOn(t, store)
	var logs bytes.Buffer
	svc.cfg.Logger = zerolog.New(&logs)
	ctx := context.Background()
	intent := func(evt, account, pi, source string) int {
		return postStripeEvent(t, svc, *now, evt, "payment_intent.succeeded", map[string]any{"id": pi, "customer": "cus_" + account, "currency": "usd", "amount_received": 2900,
			"metadata": map[string]any{"account_id": account, "source": source, "product": stripeTopUpProduct}}).Code
	}
	refunded := func(evt, pi string) {
		t.Helper()
		if rec := postStripeEvent(t, svc, *now, evt, "charge.refunded", map[string]any{"payment_intent": pi, "currency": "usd", "amount_refunded": 2900}); rec.Code != http.StatusOK {
			t.Fatalf("refund event: %d %s", rec.Code, rec.Body)
		}
	}
	sweep := func() string {
		logs.Reset()
		svc.sweepLatePayments(ctx)
		return logs.String()
	}
	for _, account := range []string{"acct_c", "acct_debt"} {
		if _, err := store.BindStripeCustomer(ctx, account, "cus_"+account, *now); err != nil {
			t.Fatal(err)
		}
		if rec := freezeCall(svc, http.MethodPost, "account-closure", account, ""); rec.Code != http.StatusOK {
			t.Fatalf("close: %d %s", rec.Code, rec.Body)
		}
	}

	// An auto-recharge has no checkout event.
	if code := intent("evt_1", "acct_c", "pi_auto", "auto_recharge"); code != http.StatusOK || len(fake.refunds) != 1 {
		t.Fatalf("auto-recharge: %d %v", code, fake.refunds)
	}
	if fake.refundForm.Get("metadata[malibu_product]") != stripeTopUpProduct || fake.refundForm.Get("metadata[reason]") != "account_closed" {
		t.Fatalf("refund label: %v", fake.refundForm)
	}
	refunded("evt_1r", "pi_auto")

	// One already refunded at Stripe, or that settled a debt, ends the event.
	fake.refuseRefund = "charge_already_refunded"
	if code := intent("evt_2", "acct_c", "pi_done", "checkout"); code != http.StatusOK {
		t.Fatalf("already refunded: %d", code)
	}
	fake.refuseRefund = ""
	if _, err := db.Exec(`UPDATE prepaid_stripe_customers SET clawback_owed_credits = 1000000 WHERE account_id = 'acct_debt'`); err != nil {
		t.Fatal(err)
	}
	if code := intent("evt_3", "acct_debt", "pi_debt", "checkout"); code != http.StatusOK || len(fake.refunds) != 1 {
		t.Fatalf("a payment that settled a debt: %d %v", code, fake.refunds)
	}
	// Stripe gives up on this one.
	fake.failRefunds = 1
	if code := intent("evt_4", "acct_c", "pi_stuck", "checkout"); code != http.StatusServiceUnavailable {
		t.Fatalf("failed refund: %d", code)
	}

	if got := sweep(); strings.Contains(got, "late_payment_unreturned") {
		t.Fatalf("reported on the first day: %s", got)
	}
	if len(fake.refunds) != 3 || fake.refunds[2] != "pi_stuck" {
		t.Fatalf("the sweep must refund again: %v", fake.refunds)
	}
	refunded("evt_4r", "pi_stuck")
	if sweep(); len(fake.refunds) != 3 {
		t.Fatalf("a second sweep on the same day: %v", fake.refunds)
	}

	*now = now.Add(25 * time.Hour)
	fake.refuseRefund = "charge_already_refunded"
	got := sweep()
	for pi, reason := range map[string]string{"pi_done": "refund_not_recorded", "pi_debt": "settled_debt"} {
		if !strings.Contains(got, `"payment_intent_id":"`+pi+`","reason":"`+reason+`"`) {
			t.Errorf("%s not reported as %s: %s", pi, reason, got)
		}
	}
	if strings.Contains(got, "pi_stuck") || strings.Contains(got, "pi_auto") || strings.Contains(got, "acct_") {
		t.Errorf("reported a finished payment or an account: %s", got)
	}

	logs.Reset()
	if rec := postStripeEvent(t, svc, *now, "evt_f", "refund.failed", map[string]any{"id": "re_9", "payment_intent": "pi_stuck", "failure_reason": "expired_or_canceled_card"}); rec.Code != http.StatusOK || !strings.Contains(logs.String(), "stripe_refund_failed") {
		t.Fatalf("failed refund: %d %s", rec.Code, logs.String())
	}
}
