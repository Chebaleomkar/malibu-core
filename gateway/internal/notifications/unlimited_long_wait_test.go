package notifications

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestRenderUnlimitedLongWaitTip(t *testing.T) {
	subject, htmlBody, text := RenderUnlimitedLongWaitTip("https://api.malibu.tech/u?token=a&b")
	if subject != UnlimitedLongWaitTipSubject {
		t.Fatalf("subject %q", subject)
	}
	for _, body := range []string{htmlBody, text} {
		for _, want := range []string{UnlimitedOverflowSettingURL, "Overflow to PAYG credits", "X-Wait-For-Slot", "Also overflow when slow-lane paced", "standard pay-as-you-go rates", "If your credits run out, those requests fail"} {
			if !strings.Contains(body, want) {
				t.Errorf("missing %q", want)
			}
		}
		if strings.Contains(body, "{{") || strings.Contains(body, "$") {
			t.Error("unfilled placeholder or a price")
		}
	}
	if !strings.Contains(htmlBody, "Pricing &amp; Billing") || !strings.Contains(text, "Pricing & Billing") {
		t.Error("Console page name")
	}
	if !strings.Contains(htmlBody, "token=a&amp;b") || !strings.Contains(text, "token=a&b") {
		t.Error("unsubscribe link escaping")
	}
}

func TestUnlimitedLongWaitTipSendsOnceIn30Days(t *testing.T) {
	now := time.Date(2026, 12, 29, 4, 0, 0, 0, time.UTC)
	signer, err := NewTokenSigner(strings.Repeat("s", 32))
	if err != nil {
		t.Fatal(err)
	}
	store, sender := newFakeNudgeStore(), &fakeNudgeSender{}
	runner, err := NewUnlimitedLongWaitTipRunner(testNudgeConfig(false), store, sender, signer,
		func(context.Context, int64, int) ([]UnlimitedLongWait, error) {
			return []UnlimitedLongWait{
				{ID: 7, AccountID: "acct_1", LastWaitUTC: now.Add(-10 * time.Minute).Format(time.RFC3339)},
				{ID: 8, AccountID: "acct_bad", LastWaitUTC: "soon"},
			}, nil
		},
		func(_ context.Context, acct string) (TrialRecipient, error) {
			return TrialRecipient{Email: acct + "@example.com", Eligible: true}, nil
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	runner.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })
	pass := func(days int) UnlimitedNudgeResult {
		t.Helper()
		now = now.AddDate(0, 0, days)
		res, err := runner.RunOnce(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// A failed send is tried again.
	sender.err = ErrTransientSend
	if res := pass(0); res.Failed != 1 {
		t.Fatalf("outage %+v", res)
	}
	sender.err = nil
	if res := pass(0); res.Sent != 1 || res.SkippedIneligible != 1 {
		t.Fatalf("first pass %+v", res)
	}
	for _, days := range []int{0, 1, 29} { // the same day, day 1 and day 30
		if res := pass(days); res.Sent != 0 || res.AlreadyClaimed != 1 {
			t.Fatalf("+%d days %+v", days, res)
		}
	}
	if res := pass(1); res.Sent != 1 {
		t.Fatalf("day 31 %+v", res)
	}
	if len(sender.sent) != 2 || sender.sent[0].IdempotencyKey != "unlimited-long-wait-tip:acct_1:period-7" {
		t.Fatalf("sent %+v", sender.sent)
	}
	if !strings.Contains(store.results[0], "|"+storage.EmailTemplateUnlimitedLongWait+"|2026-12-29|sent|") {
		t.Fatalf("results %v", store.results)
	}
}
