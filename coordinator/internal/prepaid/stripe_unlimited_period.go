package prepaid

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// A one-time wallet payment (Alipay, WeChat Pay) for one 30-day Unlimited
// period. Stripe has no recurring charge for these methods, so the payment is
// a balance top-up whose metadata asks the webhook to buy the period with it.
// Money that cannot buy the period (a card plan started meanwhile, sold out)
// stays on the balance.
const (
	stripePlanMetadataKey      = "activate_plan"
	stripePlanSeatsMetadataKey = "plan_seats"
)

// unlimitedPeriodWallets maps the wallet the buyer picked to the payment
// methods its Checkout allows. The price and the charge are always USD, but the
// buyer pays Alipay in USD only and WeChat Pay in CNY or SGD only on this
// account, so one currency view never shows both. WeChat Pay needs
// Stripe's local pricing, which offers CNY to buyers in China; Alipay stays
// allowed there because Stripe refuses a USD session with WeChat Pay alone.
var unlimitedPeriodWallets = map[string][]string{
	"alipay":     {"alipay"},
	"wechat_pay": {"wechat_pay", "alipay"},
}

// unlimitedPeriodStore is the part of billing.Store that sells a period.
type unlimitedPeriodStore interface {
	QuoteUnlimitedPeriod(ctx context.Context, accountID string, agents int, now time.Time) (int, int64, error)
	SubscribeUnlimitedAgents(ctx context.Context, accountID string, agents int, idempotencyKey string, now time.Time) (billing.UnlimitedStatus, error)
}

var _ unlimitedPeriodStore = (*billing.Store)(nil)

// unlimitedPeriodReturnURL points a balance redirect URL at the Unlimited card
// of the same page.
func unlimitedPeriodReturnURL(balanceURL, outcome string) string {
	base, _, _ := strings.Cut(balanceURL, "?")
	return base + "?plan=unlimited&checkout=" + outcome
}

// quoteUnlimitedPeriod returns the seats and price of the period the account
// can buy now. It writes the refusal itself when it returns false.
func (s *Service) quoteUnlimitedPeriod(ctx context.Context, w http.ResponseWriter, accountID string, seats int) (int, int64, bool) {
	ps, ok := s.store.(unlimitedPeriodStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Plans service unavailable")
		return 0, 0, false
	}
	seats, price, err := ps.QuoteUnlimitedPeriod(ctx, accountID, seats, s.now().UTC())
	switch {
	case err == nil:
		return seats, price, true
	case errors.Is(err, billing.ErrPlanInvalidInput):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_seats", "seats must be between 1 and "+strconv.Itoa(billing.UnlimitedMaxAgents))
	case errors.Is(err, billing.ErrUnlimitedNotRenewableYet):
		writeError(w, http.StatusConflict, "invalid_request_error", "plan_already_active", "The Unlimited plan is already active; it can be renewed within 7 days of the end of the period")
	case errors.Is(err, billing.ErrUnlimitedStripeSubscriptionActive):
		writeError(w, http.StatusConflict, "invalid_request_error", "plan_already_active", "A card subscription for the Unlimited plan is already active")
	case errors.Is(err, billing.ErrUnlimitedSalesClosed):
		writeError(w, http.StatusServiceUnavailable, "server_error", "plan_sales_closed", "Unlimited plan sales are paused")
	case errors.Is(err, billing.ErrUnlimitedSoldOut):
		writeError(w, http.StatusConflict, "invalid_request_error", "plan_sold_out", "The Unlimited plan is at capacity; try again later")
	default:
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("unlimited period quote failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Plans service unavailable")
	}
	return 0, 0, false
}

// activatePaidUnlimitedPeriod buys the Unlimited period a credited payment was
// made for. Both events of a payment call it, and Stripe repeats them; the
// payment is the idempotency key, so one payment buys one period. An error
// asks Stripe to send the event again.
func (s *Service) activatePaidUnlimitedPeriod(ctx context.Context, metadata map[string]string, accountID, paymentIntentID string, credits int64) error {
	if strings.TrimSpace(metadata[stripePlanMetadataKey]) != billing.UnlimitedTier {
		return nil
	}
	log := s.cfg.Logger.With().Str("account_id", accountID).Str("payment_intent_id", paymentIntentID).Logger()
	ps, ok := s.store.(unlimitedPeriodStore)
	if !ok {
		return errors.New("prepaid: store cannot activate an unlimited period")
	}
	seats, err := strconv.Atoi(strings.TrimSpace(metadata[stripePlanSeatsMetadataKey]))
	if err != nil || seats < 1 || seats > billing.UnlimitedMaxAgents || credits < billing.UnlimitedPriceFor(seats) {
		log.Error().Int64("credits", credits).Msg("unlimited period payment does not match its plan; kept as balance")
		return nil
	}
	_, err = ps.SubscribeUnlimitedAgents(ctx, accountID, seats, "stripe-period:"+paymentIntentID, s.now().UTC())
	switch {
	case err == nil:
		log.Info().Int("seats", seats).Msg("unlimited period activated by one-time payment")
		return nil
	case errors.Is(err, billing.ErrPlanInsufficientDeposit),
		errors.Is(err, billing.ErrUnlimitedStripeSubscriptionActive),
		errors.Is(err, billing.ErrUnlimitedNotRenewableYet),
		errors.Is(err, billing.ErrUnlimitedSalesClosed),
		errors.Is(err, billing.ErrUnlimitedSoldOut),
		errors.Is(err, billing.ErrPlanIdempotencyConflict),
		errors.Is(err, billing.ErrPlanInvalidInput):
		log.Error().Err(err).Msg("unlimited period not activated after payment; kept as balance")
		return nil
	default:
		return err
	}
}
