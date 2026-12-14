package billing

// v0.3.3 — the library reads billing's December 2026 answers by status AND code (ticket
// 20261213_consumer_compatibility). Same contract as the Python ab0t-quota 0.7.4: both suites load the
// byte-identical golden testdata/billing_error_outcomes_golden_20261213.json (see
// billing_error_outcomes_golden_20261213_test.go for the table, the waits and the new API).
//
// Before v0.3.3: a refund 503 right after a reserve was RefundFailed with no retry (the hold stranded until
// it expired — X-4); a commit 409 IDEMPOTENCY_IN_PROGRESS was CommitFailed (not retryable — G-3); a keyed
// reserve 409 IDEMPOTENCY_IN_PROGRESS failed the launch (G-4); a half-priced / non-ISO usage row was sent and
// billing's 422 swallowed (G-8 / G-9); the HTTPS lifecycle intake's 409 CONCURRENT_MODIFICATION was a
// refusal (G-12). The behavioural tests in THIS file use only the v0.3.2 API, so they were run RED against
// v0.3.2 before the fix (recorded in the ticket's LIBRARIES_EVIDENCE.md). They wait for real (0.1 s, 0.2 s).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ab0t-com/ab0t-quota-go/mesh"
	"github.com/ab0t-com/ab0t-quota-go/outbox"
	"github.com/shopspring/decimal"
)

// ---------------------------------------------------------------- a scripted billing

type answer struct {
	status     int
	body       string
	retryAfter string
}

type script struct {
	mu      sync.Mutex
	answers []answer
	paths   []string
	bodies  []map[string]any
}

func (s *script) handler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	m := map[string]any{}
	_ = json.Unmarshal(raw, &m)
	s.paths = append(s.paths, r.Method+" "+r.URL.Path)
	s.bodies = append(s.bodies, m)
	a := answer{status: 500, body: `{"detail":"unexpected extra call"}`}
	if len(s.answers) > 0 {
		a = s.answers[0]
		s.answers = s.answers[1:]
	}
	if a.retryAfter != "" {
		w.Header().Set("Retry-After", a.retryAfter)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(a.status)
	_, _ = io.WriteString(w, a.body)
}

func (s *script) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.paths)
}

func scriptedServer(t *testing.T, answers ...answer) (*Client, *script) {
	t.Helper()
	s := &script{answers: answers}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(srv.Close)
	c, err := New(mesh.URLs{Billing: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return c, s
}

func coded(code string) string {
	if code == "" {
		return `{"detail":"static"}`
	}
	return fmt.Sprintf(`{"detail":"static","code":%q}`, code)
}

// ---------------------------------------------------------------- refund 503 is retried in the call (X-4 / G-1)

func TestRefund503Then200IsRefundedInOneCall_20261213(t *testing.T) {
	c, s := scriptedServer(t,
		answer{503, coded("SERVICE_UNAVAILABLE"), ""},
		answer{503, coded("SERVICE_UNAVAILABLE"), ""},
		answer{200, `{"status":"refunded","reservation_id":"r1"}`, ""})
	got := c.RefundReservationOutcome(context.Background(), "org-1", "r1", "launch_failed")
	if got != RefundRefunded || s.calls() != 3 { // RED on v0.3.2: RefundFailed after one call
		t.Fatalf("got %s after %d calls — want refunded after 3", got, s.calls())
	}
	for _, b := range s.bodies {
		if b["reservation_id"] != "r1" || b["reason"] != "launch_failed" {
			t.Fatalf("a retry changed the request: %v", b)
		}
	}
}

func TestRefund503ThreeTimesIsFailedAfterThreeCalls_20261213(t *testing.T) {
	c, s := scriptedServer(t, answer{503, coded("SERVICE_UNAVAILABLE"), ""}, answer{503, coded("SERVICE_UNAVAILABLE"), ""},
		answer{503, coded("SERVICE_UNAVAILABLE"), ""})
	if got := c.RefundReservationOutcome(context.Background(), "org-1", "r1", ""); got != RefundFailed || s.calls() != 3 {
		t.Fatalf("got %s calls=%d — want failed after 3", got, s.calls())
	}
}

func TestRefundTransportFailureIsRetried_20261213(t *testing.T) {
	var n int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		first := n == 1
		mu.Unlock()
		if first {
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, _ := hj.Hijack()
				_ = conn.Close() // no HTTP answer at all
				return
			}
		}
		w.WriteHeader(200)
		_, _ = io.WriteString(w, `{"status":"refunded"}`)
	}))
	t.Cleanup(srv.Close)
	c, _ := New(mesh.URLs{Billing: srv.URL})
	if got := c.RefundReservationOutcome(context.Background(), "org-1", "r1", ""); got != RefundRefunded {
		t.Fatalf("got %s after %d calls", got, n)
	}
}

func TestRefundNonRetryAnswersAreOneCall_20261213(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
		want   RefundOutcome
	}{
		{409, "RESERVATION_NOT_ACTIVE", RefundAlreadyTerminal},
		{409, "RESERVATION_ALREADY_SETTLED", RefundAlreadySettled},
		{404, "RESERVATION_NOT_FOUND", RefundNotFound},
		{500, "INTERNAL_ERROR", RefundFailed},
		{403, "FORBIDDEN", RefundFailed},
	} {
		c, s := scriptedServer(t, answer{tc.status, coded(tc.code), ""})
		if got := c.RefundReservationOutcome(context.Background(), "org-1", "r1", ""); got != tc.want || s.calls() != 1 {
			t.Errorf("%d %s: got %s calls=%d", tc.status, tc.code, got, s.calls())
		}
	}
}

// ---------------------------------------------------------------- commit IDEMPOTENCY_IN_PROGRESS (G-3)

func commitIn() CommitRequest {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	r := decimal.RequireFromString("1.00")
	return CommitRequest{StartedAt: t0, StoppedAt: t0.Add(30 * time.Minute), HourlyRate: &r}
}

func TestCommitInProgressThen200IsCommitted_20261213(t *testing.T) {
	c, s := scriptedServer(t, answer{409, coded("IDEMPOTENCY_IN_PROGRESS"), ""},
		answer{200, `{"reservation_id":"r1","actual_cost":"0.50"}`, ""})
	res, err := c.CommitReservationResult(context.Background(), "org-1", "r1", commitIn())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != CommitCommitted || s.calls() != 2 { // RED on v0.3.2: failed, 1 call
		t.Fatalf("got %s calls=%d", res.Outcome, s.calls())
	}
	a, _ := json.Marshal(s.bodies[0])
	b, _ := json.Marshal(s.bodies[1])
	if !bytes.Equal(a, b) {
		t.Fatalf("a retry changed the body: %s vs %s", a, b)
	}
}

func TestCommitInProgressEveryTimeIsRetryableConflict_20261213(t *testing.T) {
	c, s := scriptedServer(t, answer{409, coded("IDEMPOTENCY_IN_PROGRESS"), ""}, answer{409, coded("IDEMPOTENCY_IN_PROGRESS"), ""},
		answer{409, coded("IDEMPOTENCY_IN_PROGRESS"), ""})
	res, err := c.CommitReservationResult(context.Background(), "org-1", "r1", commitIn())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != CommitConflict || !res.Retryable() || res.Code != "IDEMPOTENCY_IN_PROGRESS" || s.calls() != 3 {
		t.Fatalf("got %+v calls=%d", res, s.calls())
	}
}

func TestCommitOtherRetryClass409IsConflictInOneCall_20261213(t *testing.T) {
	for _, code := range []string{"IDEMPOTENCY_PRIOR_INCOMPLETE", "OPERATION_REPLAY_UNAVAILABLE"} {
		c, s := scriptedServer(t, answer{409, coded(code), ""})
		res, err := c.CommitReservationResult(context.Background(), "org-1", "r1", commitIn())
		if err != nil || res.Outcome != CommitConflict || !res.Retryable() || s.calls() != 1 {
			t.Errorf("%s: got %+v err=%v calls=%d", code, res, err, s.calls()) // RED on v0.3.2: CommitFailed
		}
	}
}

// ---------------------------------------------------------------- keyed reserve IDEMPOTENCY_IN_PROGRESS (G-4)

func TestKeyedReserveInProgressThen200ReturnsTheOneReservation_20261213(t *testing.T) {
	c, s := scriptedServer(t, answer{409, coded("IDEMPOTENCY_IN_PROGRESS"), ""},
		answer{200, `{"reservation_id":"res-1","reserved_amount":"0.35"}`, ""})
	r, err := c.ReserveFunds(context.Background(), "org-1", req())
	if err != nil || !r.Reserved() || r.ReservationID != "res-1" { // RED on v0.3.2: the 409 error
		t.Fatalf("got %+v err=%v", r, err)
	}
	if s.calls() != 2 || s.bodies[0]["request_id"] != "launch-1" || s.bodies[1]["request_id"] != "launch-1" {
		t.Fatalf("calls=%d bodies=%v", s.calls(), s.bodies)
	}
}

func TestUnkeyedReserveInProgressIsNeverRepeated_20261213(t *testing.T) {
	c, s := scriptedServer(t, answer{409, coded("IDEMPOTENCY_IN_PROGRESS"), ""})
	in := req()
	in.RequestID = ""
	if _, err := c.ReserveFunds(context.Background(), "org-1", in); err == nil || s.calls() != 1 {
		t.Fatalf("err=%v calls=%d", err, s.calls())
	}
}

// ---------------------------------------------------------------- usage billing would 422: refused locally (G-8 / G-9)

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestRecordUsageRefusesLocallyWithOneErrorAndNoCall_20261213(t *testing.T) {
	for name, in := range map[string]RecordUsageRequest{
		"cost-only":     {Cost: "1.00"},
		"fee-only":      {PlatformFee: "0.10"},
		"timestamp":     {Cost: "0", PlatformFee: "0", Timestamp: "yesterday"},
		"infinity":      {Cost: "0", PlatformFee: "0", ComputeTime: math.Inf(1)},
		"nan":           {Cost: "0", PlatformFee: "0", ComputeTime: math.NaN()},
		"negative-time": {Cost: "0", PlatformFee: "0", ComputeTime: -1},
	} {
		in.OrgID, in.UserID, in.ToolID, in.SessionID = "org-1", "u-1", "svc", "s-1"
		c, s := scriptedServer(t, answer{422, `{"detail":"Request validation failed"}`, ""})
		buf := captureLogs(t)
		if err := c.RecordUsage(context.Background(), in); err != nil {
			t.Fatalf("%s: best-effort contract: want nil, got %v", name, err)
		}
		if s.calls() != 0 { // RED on v0.3.2: sent (billing's 422 swallowed)
			t.Errorf("%s: %d HTTP calls, want 0", name, s.calls())
		}
		if n := strings.Count(buf.String(), "level=ERROR"); n != 1 || !strings.Contains(buf.String(), "record usage REFUSED") {
			t.Errorf("%s: want exactly one ERROR naming the refusal, got %q", name, buf.String())
		}
	}
}

func TestRecordUsageControlValidRowsAreSent_20261213(t *testing.T) {
	c, s := scriptedServer(t, answer{200, `{}`, ""}, answer{200, `{}`, ""})
	base := RecordUsageRequest{OrgID: "org-1", UserID: "u-1", ToolID: "svc", SessionID: "s-1"}
	priced := base
	priced.Cost, priced.PlatformFee, priced.Timestamp = "0", "0", "2026-12-13T10:00:00Z"
	if err := c.RecordUsage(context.Background(), priced); err != nil {
		t.Fatal(err)
	}
	if err := c.RecordUsage(context.Background(), base); err != nil { // neither price: billing prices it
		t.Fatal(err)
	}
	if s.calls() != 2 {
		t.Fatalf("calls=%d", s.calls())
	}
}

// ---------------------------------------------------------------- HTTPS lifecycle intake retry-class 409 (G-12)

func TestLifecycleIntakeConcurrentModificationIsRetried_20261213(t *testing.T) {
	s := &lcSrv{statuses: []int{409, 200}, replies: []string{coded("CONCURRENT_MODIFICATION"), `{"accepted":true,"outcome":"processed"}`}}
	p, _ := lcPublisher(t, s)
	if err := p.Publish(context.Background(), lcRecord("org-1")); err != nil || s.count() != 2 {
		t.Fatalf("err=%v calls=%d — a retry-class 409 must be retried, not refused", err, s.count()) // RED on v0.3.2
	}
}

func TestLifecycleIntakeOther409KeepsTheRefusedPath_20261213(t *testing.T) {
	s := &lcSrv{statuses: []int{409}, replies: []string{coded("LIFECYCLE_EVENT_REFUSED")}}
	p, _ := lcPublisher(t, s)
	if err := p.Publish(context.Background(), lcRecord("org-1")); !errors.Is(err, outbox.ErrPublishRefused) || s.count() != 1 {
		t.Fatalf("err=%v calls=%d", err, s.count())
	}
}
