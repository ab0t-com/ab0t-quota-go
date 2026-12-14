package billing

// What a billing ERROR answer means to this library — read from the status AND billing's code (v0.3.3).
//
// Billing answers a refusal with {"detail", "code"}: the HTTP status says the class, the stable top-level
// `code` says which one. Since billing's December 2026 release several codes share one status and mean
// opposite things — a 409 RESET_SOURCE_TIER_MISMATCH is a deliberate refusal ("skip"), a 409
// CONCURRENT_MODIFICATION is a lost race ("retry") — so a decision made from the status alone is wrong for
// one of them. Every money path in this library decides through ClassifyBillingAnswer; the table is the
// golden testdata/billing_error_outcomes_golden_20261213.json, byte-identical in the Python ab0t-quota
// 0.7.4 (tests/). The grant / reset / tier routes have no caller in this library yet (no Stripe route);
// their rows are here so a future one inherits them.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/ab0t-com/ab0t-quota-go/internal/httpx"
)

// Classification is the library's reading of one billing error answer on one route. Outcome is the final
// answer when every attempt gets this billing answer; RetryInCall means the library first repeats the SAME
// request (same key, same body), at most 3 attempts in total, waiting RetryWait.
type Classification struct {
	Outcome     string
	RetryInCall bool
}

var retryClass409 = map[string]bool{
	"CONCURRENT_MODIFICATION":      true, // a lost race
	"IDEMPOTENCY_IN_PROGRESS":      true, // the same key still in flight
	"IDEMPOTENCY_PRIOR_INCOMPLETE": true, // an earlier attempt with this key to finish
	"OPERATION_REPLAY_UNAVAILABLE": true, // applied, the original answer not readable yet
}

// IsRetryClass409 reports a 409 whose code billing documents as "retry the same request".
func IsRetryClass409(status int, code string) bool {
	return status == 409 && retryClass409[strings.TrimSpace(code)]
}

const inCallAttempts = 3

var inCallBackoff = [...]time.Duration{100 * time.Millisecond, 200 * time.Millisecond}

// RetryAfterCap is the longest one in-call wait (a longer Retry-After is shortened to it): an in-call
// retry never blocks a caller for long.
const RetryAfterCap = 2 * time.Second

// RetryWait is the wait before in-call repeat `retry` (1-based): min(RetryAfterCap, max(backoff, retryAfter)),
// backoff 100 ms then 200 ms.
func RetryWait(retry int, retryAfter time.Duration) time.Duration {
	i := retry
	if i < 1 {
		i = 1
	}
	if i > len(inCallBackoff) {
		i = len(inCallBackoff)
	}
	w := inCallBackoff[i-1]
	if retryAfter > w {
		w = retryAfter
	}
	if w > RetryAfterCap {
		w = RetryAfterCap
	}
	return w
}

// ParseRetryAfter reads a Retry-After value (delta-seconds or an HTTP date) relative to now; ok is false
// (and the duration 0) when it is absent, unreadable or negative.
func ParseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	d := httpx.ParseRetryAfter(v, now)
	return d, d > 0
}

var billingRoutes = []string{"refund", "commit", "reserve_keyed", "reserve_unkeyed", "tier", "grant", "reset",
	"settle", "lifecycle_intake", "signup_gift"}

// BillingRoutes lists the routes ClassifyBillingAnswer knows.
func BillingRoutes() []string { return append([]string(nil), billingRoutes...) }

func transient(status int) bool {
	return status == 429 || status == 500 || status == 502 || status == 503 || status == 504
}

// ClassifyBillingAnswer is the library's reading of one billing error answer (status + top-level code, ""
// when billing sent none) on route (one of BillingRoutes). An unknown route is an error, never a default.
func ClassifyBillingAnswer(route string, status int, code string) (Classification, error) {
	code = strings.TrimSpace(code)
	switch route {
	case "refund":
		if status == 502 || status == 503 || status == 504 || (status == 409 && code == "IDEMPOTENCY_IN_PROGRESS") {
			return Classification{"failed", true}, nil
		}
		switch {
		case status == 409 && code == "RESERVATION_NOT_ACTIVE":
			return Classification{string(RefundAlreadyTerminal), false}, nil
		case status == 409 && code == "RESERVATION_ALREADY_SETTLED":
			return Classification{string(RefundAlreadySettled), false}, nil
		case status == 404 && code == "RESERVATION_NOT_FOUND":
			return Classification{string(RefundNotFound), false}, nil
		}
		return Classification{string(RefundFailed), false}, nil
	case "commit":
		return Classification{string(ClassifyCommitError(status, code)), status == 409 && code == "IDEMPOTENCY_IN_PROGRESS"}, nil
	case "reserve_keyed", "reserve_unkeyed":
		switch status {
		case 402:
			return Classification{string(ReserveInsufficientFunds), false}, nil
		case 429:
			return Classification{string(ReserveLimited), false}, nil
		}
		return Classification{"error", route == "reserve_keyed" && status == 409 && code == "IDEMPOTENCY_IN_PROGRESS"}, nil
	case "tier":
		return Classification{"error", status == 409 && code == "CONCURRENT_MODIFICATION"}, nil
	case "grant":
		if transient(status) || IsRetryClass409(status, code) {
			return Classification{"deferred_transient", false}, nil
		}
		return Classification{"failed_permanent", false}, nil
	case "reset":
		if status == 409 {
			switch {
			case code == "" || code == "RESET_SOURCE_TIER_MISMATCH":
				return Classification{"skipped_safety_check", false}, nil
			case retryClass409[code]:
				return Classification{"deferred_transient", false}, nil
			}
			return Classification{"failed", false}, nil
		}
		if transient(status) {
			return Classification{"deferred_transient", false}, nil
		}
		return Classification{"failed", false}, nil
	case "settle":
		// The rows both libraries share (quota.classifySettleError is the path): 400 / 422 and billing's coded
		// 404 BILLING_ACCOUNT_NOT_FOUND are permanent; everything else retries — every 409, 5xx, 408, 429 and the
		// configuration faults 401 / 403 / a route 404 (aligned with Python 0.7.4, 2026-12-14).
		if status == 400 || status == 422 || (status == 404 && code == "BILLING_ACCOUNT_NOT_FOUND") {
			return Classification{"unsettleable", false}, nil
		}
		return Classification{"retry", false}, nil
	case "lifecycle_intake":
		if status == 408 || status == 429 || status >= 500 || IsRetryClass409(status, code) {
			return Classification{"retry", true}, nil
		}
		return Classification{"refused", false}, nil
	case "signup_gift":
		return Classification{"not_granted", transient(status) || IsRetryClass409(status, code)}, nil
	}
	return Classification{}, fmt.Errorf("billing: unknown billing route %q (known: %s)", route, strings.Join(billingRoutes, ", "))
}

// httpCode returns the status and billing's top-level code of an *httpx.Error (0, "" otherwise).
func httpCode(err error) (int, string, *httpx.Error) {
	var he *httpx.Error
	if !errors.As(err, &he) {
		return 0, "", nil
	}
	status, body := errorBody(err)
	code, _ := body["code"].(string)
	return status, strings.TrimSpace(code), he
}

// SetRetrySleep replaces the wait between in-call retries (v0.3.3; tests, custom clocks). nil restores
// the default (a timer that also ends on ctx cancellation).
func (c *Client) SetRetrySleep(f func(ctx context.Context, d time.Duration) error) {
	if c != nil {
		c.sleep = f
	}
}

func (c *Client) retrySleep(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	return sleepCtx(ctx, d)
}

// retrying runs call, repeating it while billing's answer is one the shared table marks RetryInCall for
// route — at most inCallAttempts in total, waiting RetryWait (honours Retry-After, capped). With
// retryTransport, an error with no HTTP answer (connect failure, timeout) is repeated too. The last error
// is returned unchanged.
func (c *Client) retrying(ctx context.Context, route string, retryTransport bool, call func() error) error {
	for attempt := 1; ; attempt++ {
		err := call()
		if err == nil || attempt >= inCallAttempts || ctx.Err() != nil || errors.Is(err, ErrInvalidRequest) {
			return err
		}
		var wait time.Duration
		status, code, he := httpCode(err)
		if he != nil {
			cls, cerr := ClassifyBillingAnswer(route, status, code)
			if cerr != nil || !cls.RetryInCall {
				return err
			}
			wait = RetryWait(attempt, he.RetryAfter())
		} else {
			if !retryTransport {
				return err
			}
			wait = RetryWait(attempt, 0)
		}
		slog.Warn("billing retry — repeating the same request", "route", route, "status", status, "code", code,
			"attempt", attempt, "of", inCallAttempts, "wait", wait.String())
		if serr := c.retrySleep(ctx, wait); serr != nil {
			return err
		}
	}
}

// ---------------------------------------------------------------- usage rows billing refuses (A-7)

// Usage refusal reasons (UsageRowRefusal).
const (
	UsageHalfPriced  = "half_priced"
	UsageTimestamp   = "timestamp"
	UsageComputeTime = "compute_time"
)

var usageRefusalText = map[string]string{
	UsageHalfPriced: `Cost and PlatformFee must both be sent, or neither (Cost "0" + PlatformFee "0" for a metering ` +
		`row; leave both empty to let billing price it)`,
	UsageTimestamp:   "Timestamp must be an ISO 8601 date-time (e.g. 2026-12-13T10:00:00Z)",
	UsageComputeTime: "ComputeTime must be a finite number >= 0",
}

// UsageRowRefusal says why billing would refuse this usage row with 422 ("" = send it): exactly one of
// Cost / PlatformFee set (UsageHalfPriced — billing honours a caller price only when both are sent), a
// Timestamp that is not an ISO 8601 date-time (UsageTimestamp), a ComputeTime that is NaN, infinite or
// negative (UsageComputeTime). The first that applies.
func UsageRowRefusal(in RecordUsageRequest) string {
	if (in.Cost == "") != (in.PlatformFee == "") {
		return UsageHalfPriced
	}
	if in.Timestamp != "" && !isoDateTime(in.Timestamp) {
		return UsageTimestamp
	}
	if math.IsNaN(in.ComputeTime) || math.IsInf(in.ComputeTime, 0) || in.ComputeTime < 0 {
		return UsageComputeTime
	}
	return ""
}

var isoLayouts = func() []string {
	var out []string
	for _, base := range []string{"2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02T15"} {
		for _, zone := range []string{"", "-07:00", "-0700", "-07", "-07:00:00"} {
			out = append(out, base+zone)
		}
	}
	return append(out, "2006-01-02")
}()

// Forms Python's datetime.fromisoformat (billing's parser) accepts that Go layouts cannot express — the basic
// format (20261213T100000) and week dates (2026-W50-1). They are sent and billing decides (never refused here).
var isoUnjudged = regexp.MustCompile(`^\d{8}|^\d{4}-?W\d{2}`)

// isoDateTime is billing's rule (datetime.fromisoformat(text.replace("Z", "+00:00"))) as far as Go layouts
// express it: an extended-form date, optionally a time (any single separator), fraction (. or ,) and offset.
func isoDateTime(s string) bool {
	if isoUnjudged.MatchString(s) {
		return true
	}
	t := strings.ReplaceAll(s, "Z", "+00:00")
	if len(t) > 10 && t[4] == '-' && t[7] == '-' {
		t = t[:10] + "T" + t[11:] // Python accepts any single character between the date and the time
	}
	t = strings.Replace(t, ",", ".", 1)
	for _, layout := range isoLayouts {
		if _, err := time.Parse(layout, t); err == nil {
			return true
		}
	}
	return false
}
