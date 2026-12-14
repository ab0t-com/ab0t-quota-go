# Client notice — ab0t-quota-go v0.3.3

*Copy/paste to any team whose Go service depends on `github.com/ab0t-com/ab0t-quota-go`.*

---

**Subject: ab0t-quota-go v0.3.3: upgrade before billing's December release — a refund right after a reserve is
retried instead of stranding the hold.**

**v0.3.3** is a PATCH release. Your code compiles unchanged and nothing you configured changes meaning.

Billing (December 2026) adds retryable answers: 503 on `/refund` right after a reserve, 409 `CONCURRENT_MODIFICATION`
on the tier write and on settle, 503 + `Retry-After` when a grant / reset race is lost every time (v0.3.3 also reads a
409 there), and 409 `IDEMPOTENCY_IN_PROGRESS` instead of most
`IDEMPOTENCY_PRIOR_INCOMPLETE`. It also refuses half-priced or unreadable usage (422). This release retries the
retryable ones with the same key, never treats a race as "skip" or "permanent", and refuses invalid usage locally with
an ERROR instead of losing it silently.

| What | v0.3.2 | v0.3.3 | Who must act |
|---|---|---|---|
| **Refund right after a reserve** (`RefundReservationOutcome`, `meter.Run.Abort` / `Close`) | billing's 503 → `RefundFailed`, the hold stranded until it expired (low-balance orgs then got 402) | repeated in the call (≤ 3 attempts, ≤ 2 s per wait) → refunded | everyone who refunds holds: **upgrade before billing's release** |
| Keyed reserve still in flight (409 `IDEMPOTENCY_IN_PROGRESS`) | error — the meter's launch failed | repeated with the same `RequestID` → the one reservation | nobody |
| Commit still in flight | `CommitFailed` ("don't retry") | repeated, then `CommitConflict` (retryable) | nobody |
| HTTPS lifecycle intake 409 `CONCURRENT_MODIFICATION` | refused | retried, then PENDING in the outbox | nobody |
| Usage with only `Cost` or only `PlatformFee`, a non-ISO `Timestamp`, a NaN / infinite / negative `ComputeTime` | sent, billing's 422 swallowed (WARN) | not sent: ERROR `billing record usage REFUSED before sending`, nil | if you see that ERROR, fix the caller |

## What to do

```bash
go get github.com/ab0t-com/ab0t-quota-go@v0.3.3
```

1. **Upgrade before billing's December 2026 release** if you refund holds (directly or through the meter).
2. Search your logs for `record usage REFUSED` after the upgrade; each one names the rule a caller broke.
3. In tests that mock billing, `client.SetRetrySleep(...)` removes the real waits. Details:
   `migrations/v0.3.2-to-v0.3.3/MIGRATION.md`.

Questions: reply to this notice.
