package plansapi

import (
	"net/http"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// UnlimitedLongWaitsPath mounts the read-only internal query the gateway uses
// to tell subscribers with long slow-lane waits about PAYG overflow.
const UnlimitedLongWaitsPath = "/internal/plans/unlimited/long-waits"

const (
	defaultLongWaitWithinMinutes = 2 * 60
	maxLongWaitWithinMinutes     = int(billing.MaxUnlimitedLongWaitWindow / time.Minute)
)

// NewUnlimitedLongWaitHandler serves GET /internal/plans/unlimited/long-waits
// behind internal gateway bearer auth. It returns ids and times only.
func NewUnlimitedLongWaitHandler(deps UnlimitedNudgeDeps) http.Handler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deps.GatewayServiceToken == "" || auth.GatewayInternalBearerMatches(r.Header, deps.GatewayServiceToken) == auth.BearerKindNone {
			writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		if deps.Store == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Plans service unavailable")
			return
		}
		q := r.URL.Query()
		within, okWithin := parseIntQueryParam(q.Get("within_minutes"), defaultLongWaitWithinMinutes)
		limit, okLimit := parseIntQueryParam(q.Get("limit"), defaultNudgeLimit)
		afterID, okAfter := parseInt64QueryParam(q.Get("after_id"), 0)
		if !okWithin || within < 1 || within > maxLongWaitWithinMinutes || !okLimit || limit < 1 || limit > maxNudgeLimit || !okAfter || afterID < 0 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_query", "within_minutes must be 1-1440, limit 1-500 and after_id non-negative")
			return
		}
		waits, err := deps.Store.ListUnlimitedLongWaits(r.Context(), time.Duration(within)*time.Minute, afterID, limit, deps.Now().UTC())
		if err != nil {
			deps.Logger.Warn().Err(err).Msg("unlimited long waits query failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not query long waits")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "waits": waits})
	})
}
