# MIGRATION v0.3.2 → v0.3.3 (ab0t-quota-go)

**PATCH.** Your code compiles unchanged, nothing was removed, nothing you configured changes meaning. Every change
reads a billing answer that billing documents as "retry" or "invalid" the way billing means it. Same contract as the
Python `ab0t-quota` 0.7.4 (shared vectors `testdata/billing_error_outcomes_golden_20261213.json`).

## Why now

Billing's December 2026 release (built, deploying after the libraries) changes these answers:

| Billing answer (new) | Where | v0.3.2 | v0.3.3 |
|---|---|---|---|
| 503 `SERVICE_UNAVAILABLE` "Refund temporarily unavailable; retry request" | `/refund` right after `/reserve` | `RefundFailed`, no retry → hold stranded until expiry; `Run.Abort` logs "refund FAILED" | repeated in the call (3 attempts) → `RefundRefunded` |
| 409 `IDEMPOTENCY_IN_PROGRESS` | keyed `/reserve` | an error → the meter's launch fails | repeated with the same `RequestID` → the one reservation |
| same | `/commit` | `CommitFailed` (not retryable) | repeated, then `CommitConflict` (retryable) |
| 409 `CONCURRENT_MODIFICATION` / `IDEMPOTENCY_*` | HTTPS lifecycle intake | refused (`outbox.ErrPublishRefused`) | retried like a 503, then PENDING |
| 422 for half-priced / non-ISO / non-finite usage | `/usage` | sent, 422 swallowed (WARN) | not sent: one `slog.Error`, nil |

## What you change

Nothing, in the common case. Check these if they apply:

1. **You branch on `httpx.IsStatus(err, 409)` / a 409 status yourself**: read billing's `code` too —
   `billing.ClassifyBillingAnswer(route, status, code)` gives the library's reading; `billing.IsRetryClass409` answers
   "may the same request succeed if repeated?".
2. **You alert on the WARN `billing record usage failed`** to find lost rows: a row billing would refuse is now the
   ERROR `billing record usage REFUSED before sending` with `reason=half_priced|timestamp|compute_time`. Set both
   `Cost` and `PlatformFee` (`"0"`/`"0"` for a metering row — or use `RecordResourceUsage`), or neither.
   `billing.UsageRowRefusal(row)` checks a row up front.
3. **Tests that count HTTP calls** against a mocked billing that answers 503 / 502 / 504 to `/refund`, or 409
   `IDEMPOTENCY_IN_PROGRESS` to a keyed `/reserve` or `/commit`: expect up to 3 calls. Remove the real waits with
   `client.SetRetrySleep(func(context.Context, time.Duration) error { return nil })`.
4. **Your own retry loop around refunds / commits / keyed reserves** still works (every repeat is keyed); the library
   now repeats first (≤ 3 attempts, ≤ 2 s per wait, and it stops when your context ends).

The Go library has no Stripe route and no tier write, so the Python 0.7.4 grant / reset / tier fixes have no Go
counterpart to change; their rows are in the shared golden for a future one.

## Rollback

`go get github.com/ab0t-com/ab0t-quota-go@v0.3.2`. Safe at any time; the v0.3.2 readings (and their losses once
billing's December release is live) come back.
