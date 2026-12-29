package billing

import (
	"context"
	"fmt"
	"time"
)

const (
	// UnlimitedLongWaitMin is the slow-lane wait from which the gateway tells a
	// subscriber about PAYG overflow.
	UnlimitedLongWaitMin = 5 * time.Minute
	// MaxUnlimitedLongWaitWindow bounds how far back the listing looks.
	MaxUnlimitedLongWaitWindow = 24 * time.Hour
	maxUnlimitedLongWaitLimit  = 500
)

// UnlimitedLongWait is a paid subscriber whose slow-lane request was recently
// told to wait at least UnlimitedLongWaitMin. LastWaitUTC is the last paced
// request, of any length, in an hour with such a wait.
type UnlimitedLongWait struct {
	ID          int64  `json:"id"` // the current plan_fee_charges period
	AccountID   string `json:"account_id"`
	LastWaitUTC string `json:"last_wait_utc"`
}

// ListUnlimitedLongWaits returns, by ascending id above afterID, the accounts
// with a long slow-lane wait in an hour bucket that reaches into the window,
// a current unrevoked period longer than the trial, and slow-lane overflow off.
func (s *Store) ListUnlimitedLongWaits(ctx context.Context, within time.Duration, afterID int64, limit int, now time.Time) ([]UnlimitedLongWait, error) {
	if within <= 0 || within > MaxUnlimitedLongWaitWindow || afterID < 0 || limit < 1 || limit > maxUnlimitedLongWaitLimit {
		return nil, ErrPlanInvalidInput
	}
	nowMs := now.UTC().UnixMilli()
	rows, err := s.reader().QueryContext(ctx, `
WITH waits AS (
    SELECT account_id, MAX(last_paced_at_ms) AS last_ms
      FROM unlimited_paced_hourly INDEXED BY idx_unlimited_paced_hourly_bucket
     WHERE hour_bucket_ms >= ?1 AND max_retry_after_ms >= ?2
     GROUP BY account_id)
SELECT MAX(plan_fee_charges.id) AS period_id, waits.account_id, waits.last_ms
  FROM waits JOIN plan_fee_charges ON plan_fee_charges.account_id = waits.account_id
 WHERE tier = 'unlimited' AND period_start_ms <= ?3 AND period_end_ms > ?3
   AND period_end_ms - period_start_ms > ?4
   AND `+unrevokedFeeSQL+`
   AND NOT EXISTS (SELECT 1 FROM unlimited_busy_settings b
        WHERE b.account_id = waits.account_id AND b.slow_lane_overflow = 1)
 GROUP BY waits.account_id
HAVING period_id > ?5
 ORDER BY period_id LIMIT ?6`,
		unlimitedHourBucketMs(nowMs-within.Milliseconds()), UnlimitedLongWaitMin.Milliseconds(),
		nowMs, UnlimitedTrialDuration.Milliseconds(), afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("unlimited plan: long waits: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []UnlimitedLongWait{}
	for rows.Next() {
		var w UnlimitedLongWait
		var lastMs int64
		if err := rows.Scan(&w.ID, &w.AccountID, &lastMs); err != nil {
			return nil, fmt.Errorf("unlimited plan: scan long wait: %w", err)
		}
		w.LastWaitUTC = time.UnixMilli(lastMs).UTC().Format(time.RFC3339)
		out = append(out, w)
	}
	return out, rows.Err()
}
