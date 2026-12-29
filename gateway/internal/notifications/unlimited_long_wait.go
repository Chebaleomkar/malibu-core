package notifications

import (
	"context"
	"errors"
	"html"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// UnlimitedOverflowSettingURL opens the busy-behavior setting in Console.
const UnlimitedOverflowSettingURL = "https://malibu.tech/console/balance/?action=unlimited-overflow"

const (
	unlimitedLongWaitPoll = 15 * time.Minute
	// The cooldown counts from the day of the wait, and the email can go out up
	// to a day later: 31 keeps two emails at least 30 days apart.
	unlimitedLongWaitCooldownDays = 31
)

// UnlimitedLongWait is one paid subscriber with a recent long slow-lane wait,
// from the coordinator's long-waits endpoint.
type UnlimitedLongWait struct {
	ID          int64  `json:"id"`
	AccountID   string `json:"account_id"`
	LastWaitUTC string `json:"last_wait_utc"`
}

// UnlimitedLongWaitFetcher loads a page of long waits with ID > afterID.
type UnlimitedLongWaitFetcher func(ctx context.Context, afterID int64, limit int) ([]UnlimitedLongWait, error)

// NewUnlimitedLongWaitTipRunner tells subscribers whose slow-lane requests had
// a long wait how to run them on PAYG credits, at most once in 30 days.
func NewUnlimitedLongWaitTipRunner(
	cfg config.NotificationsConfig,
	store UnlimitedNudgeStore,
	sender Sender,
	signer *TokenSigner,
	fetcher UnlimitedLongWaitFetcher,
	lookup TrialRecipientLookup,
	paused PausedFunc,
) (*UnlimitedNudgeRunner, error) {
	if fetcher == nil {
		return nil, errors.New("unlimited long wait tip: missing dependency")
	}
	return newUnlimitedMailRunner(unlimitedMail{
		name:         "unlimited-long-wait-tip",
		template:     storage.EmailTemplateUnlimitedLongWait,
		poll:         unlimitedLongWaitPoll,
		resend:       true,
		cooldownDays: unlimitedLongWaitCooldownDays,
		fetch: func(ctx context.Context, afterID int64) ([]unlimitedMailTarget, error) {
			waits, err := fetcher(ctx, afterID, unlimitedNudgeFetchLimit)
			out := make([]unlimitedMailTarget, len(waits))
			for i, w := range waits {
				out[i] = unlimitedMailTarget{ID: w.ID, AccountID: w.AccountID, render: RenderUnlimitedLongWaitTip}
				if at, pErr := time.Parse(time.RFC3339, w.LastWaitUTC); pErr == nil {
					out[i].DayUTC = at.UTC().Format("2006-01-02")
					// The day can move between a failed send and its retry; the period does not.
					out[i].Ref = "period-" + strconv.FormatInt(w.ID, 10)
				}
			}
			return out, err
		},
	}, cfg, store, sender, signer, lookup, paused)
}

// UnlimitedLongWaitTipSubject is the subject of the long-wait email.
const UnlimitedLongWaitTipSubject = "Long waits on your Malibu Unlimited Plan"

const unlimitedLongWaitTipHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <title>Long waits on your Malibu Unlimited Plan</title>
</head>
<body style="margin:0;padding:0;background-color:#F3F6F8;font-family:'Hanken Grotesk',-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;">
  <table role="presentation" width="100%" cellspacing="0" cellpadding="0" border="0" style="background-color:#F3F6F8;">
    <tr>
      <td align="center" style="padding:32px 16px;">
        <table role="presentation" width="560" cellspacing="0" cellpadding="0" border="0" style="width:100%;max-width:560px;background-color:#143A45;border-radius:16px;">
          <tr>
            <td style="padding:32px;">
              <p style="margin:0 0 24px 0;font-size:20px;font-weight:700;color:#FAFBFF;">Malibu</p>
              <h1 style="margin:0 0 10px 0;font-size:26px;line-height:1.25;font-weight:700;color:#FAFBFF;">Skip the slow-lane waits with credits.</h1>
              <p style="margin:0 0 16px 0;font-size:15px;line-height:1.55;color:#B8D0D8;">Some of your Unlimited requests had a long wait after very heavy use. Your plan still works and never charges extra by itself. If you want to skip the waits, you can pay for those requests with pay-as-you-go credits:</p>
              <ol style="margin:0 0 16px 0;padding-left:22px;font-size:15px;line-height:1.55;color:#B8D0D8;">
                <li style="margin:0 0 6px 0;">Add credits in Console, under Pricing &amp; Billing.</li>
                <li style="margin:0 0 6px 0;">Under &ldquo;When all slots are busy&rdquo;, choose &ldquo;Overflow to PAYG credits&rdquo;.</li>
                <li style="margin:0 0 6px 0;">Tick &ldquo;Also overflow when slow-lane paced&rdquo; and save.</li>
              </ol>
              <p style="margin:0 0 24px 0;font-size:15px;line-height:1.55;color:#B8D0D8;">Every request the slow lane would delay, even briefly, then runs right away and is billed to your credits at standard pay-as-you-go rates. Requests are also billed when all your slots are busy. Requests sent with an X-Wait-For-Slot header still follow the header. If your credits run out, those requests fail until you add more or switch back to &ldquo;Wait for a slot&rdquo;.</p>
              <table role="presentation" cellspacing="0" cellpadding="0" border="0">
                <tr>
                  <td style="background-color:#F76B57;border-radius:10px;">
                    <a href="{{SettingURL}}" target="_blank" style="display:inline-block;padding:13px 22px;font-size:14px;font-weight:700;color:#FAFBFF;text-decoration:none;">Open the setting &rarr;</a>
                  </td>
                </tr>
              </table>
              <p style="margin:24px 0 0 0;font-size:12px;line-height:1.6;color:#8FB3BE;">You can change this at any time. Full speed also returns by itself as your use over the last 24 hours goes down.</p>
            </td>
          </tr>
        </table>
        <p style="padding:18px 8px 0 8px;margin:0;font-size:12px;line-height:1.5;color:#64748B;">
          Malibu &middot; <a href="{{UnsubscribeURL}}" target="_blank" style="color:#143A45;text-decoration:underline;">Unsubscribe in one click</a>
        </p>
      </td>
    </tr>
  </table>
</body>
</html>
`

const unlimitedLongWaitTipText = `Skip the slow-lane waits with credits.

Some of your Unlimited requests had a long wait after very heavy use. Your plan still works and never charges extra by itself. If you want to skip the waits, you can pay for those requests with pay-as-you-go credits:

1. Add credits in Console, under Pricing & Billing.
2. Under "When all slots are busy", choose "Overflow to PAYG credits".
3. Tick "Also overflow when slow-lane paced" and save.

Every request the slow lane would delay, even briefly, then runs right away and is billed to your credits at standard pay-as-you-go rates. Requests are also billed when all your slots are busy. Requests sent with an X-Wait-For-Slot header still follow the header. If your credits run out, those requests fail until you add more or switch back to "Wait for a slot".

Open the setting: {{SettingURL}}

You can change this at any time. Full speed also returns by itself as your use over the last 24 hours goes down.

---
Malibu
Unsubscribe in one click: {{UnsubscribeURL}}
`

// RenderUnlimitedLongWaitTip returns the subject, HTML and plain-text bodies
// of the long-wait email.
func RenderUnlimitedLongWaitTip(unsubscribeURL string) (subject, htmlBody, textBody string) {
	fill := func(body string, esc func(string) string) string {
		return strings.NewReplacer(
			"{{SettingURL}}", esc(UnlimitedOverflowSettingURL),
			unsubscribePlaceholder, esc(unsubscribeURL),
		).Replace(body)
	}
	return UnlimitedLongWaitTipSubject, fill(unlimitedLongWaitTipHTML, html.EscapeString),
		fill(unlimitedLongWaitTipText, func(s string) string { return s })
}
