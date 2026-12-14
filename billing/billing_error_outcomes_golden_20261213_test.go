package billing

// v0.3.3 — the shared golden testdata/billing_error_outcomes_golden_20261213.json (byte-identical to the Python
// ab0t-quota 0.7.4 tests/ copy) read by this library: every (route, status, code) row, each route's default, the
// retry-class codes, the wait rule and its vectors, the usage-body verdicts; plus the v0.3.3 API (SetRetrySleep,
// httpx.Error.RetryAfter) and the waits the in-call retries take.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/ab0t-com/ab0t-quota-go/internal/httpx"
)

type outcomesGolden struct {
	RetryClass409Codes []string `json:"retry_class_409_codes"`
	RetryPolicy        struct {
		InCallAttempts           int       `json:"in_call_attempts"`
		InCallBackoffSeconds     []float64 `json:"in_call_backoff_seconds"`
		RetryAfterCapSeconds     float64   `json:"retry_after_cap_seconds"`
		SignupGiftAttempts       int       `json:"signup_gift_attempts"`
		SignupGiftBackoffSeconds []float64 `json:"signup_gift_backoff_seconds"`
		WaitVectors              []struct {
			Retry       int     `json:"retry"`
			RetryAfter  *string `json:"retry_after"`
			WaitSeconds float64 `json:"wait_seconds"`
		} `json:"wait_vectors"`
	} `json:"retry_policy"`
	Routes map[string]struct {
		Default struct {
			Outcome     string `json:"outcome"`
			RetryInCall bool   `json:"retry_in_call"`
			ProbeStatus int    `json:"probe_status"`
		} `json:"default"`
		Rows []struct {
			Status      int     `json:"status"`
			Code        *string `json:"code"`
			Outcome     string  `json:"outcome"`
			RetryInCall bool    `json:"retry_in_call"`
		} `json:"rows"`
	} `json:"routes"`
	UsageBody struct {
		Cases []map[string]string `json:"cases"`
	} `json:"usage_body"`
}

func loadOutcomesGolden(t *testing.T) outcomesGolden {
	t.Helper()
	raw, err := os.ReadFile("../testdata/billing_error_outcomes_golden_20261213.json")
	if err != nil {
		t.Fatal(err)
	}
	var g outcomesGolden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func secs(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

func TestGolden_EveryRowIsHowTheLibraryReadsBilling_20261213(t *testing.T) {
	g := loadOutcomesGolden(t)
	n := 0
	for route, spec := range g.Routes {
		for _, r := range spec.Rows {
			code := ""
			if r.Code != nil {
				code = *r.Code
			}
			got, err := ClassifyBillingAnswer(route, r.Status, code)
			if err != nil {
				t.Fatalf("%s: %v", route, err)
			}
			if got.Outcome != r.Outcome || got.RetryInCall != r.RetryInCall {
				t.Errorf("%s %d %q: got %+v, golden %s/%v", route, r.Status, code, got, r.Outcome, r.RetryInCall)
			}
			n++
		}
		probe := spec.Default.ProbeStatus
		if probe == 0 {
			probe = 418
		}
		got, _ := ClassifyBillingAnswer(route, probe, "TEAPOT")
		if got.Outcome != spec.Default.Outcome || got.RetryInCall != spec.Default.RetryInCall {
			t.Errorf("%s default (probe %d): got %+v", route, probe, got)
		}
	}
	if n < 80 {
		t.Fatalf("only %d golden rows read", n)
	}
	if len(g.Routes) != len(BillingRoutes()) {
		t.Fatalf("routes: golden %d, library %v", len(g.Routes), BillingRoutes())
	}
	for _, r := range BillingRoutes() {
		if _, ok := g.Routes[r]; !ok {
			t.Errorf("library route %q is not in the golden", r)
		}
	}
	if _, err := ClassifyBillingAnswer("refnud", 503, ""); err == nil {
		t.Fatal("an unknown route must be refused, never defaulted")
	}
}

func TestGolden_RetryClassAndPolicy_20261213(t *testing.T) {
	g := loadOutcomesGolden(t)
	if len(g.RetryClass409Codes) != len(retryClass409) {
		t.Fatalf("retry class: golden %v, library %v", g.RetryClass409Codes, retryClass409)
	}
	for _, c := range g.RetryClass409Codes {
		if !IsRetryClass409(409, c) || IsRetryClass409(400, c) {
			t.Errorf("retry class %q", c)
		}
	}
	if IsRetryClass409(409, "RESET_SOURCE_TIER_MISMATCH") || IsRetryClass409(409, "") {
		t.Error("a refusal / an uncoded 409 is not retry class")
	}
	p := g.RetryPolicy
	if p.InCallAttempts != inCallAttempts {
		t.Fatalf("attempts: golden %d, library %d", p.InCallAttempts, inCallAttempts)
	}
	if len(p.InCallBackoffSeconds) != len(inCallBackoff) {
		t.Fatalf("backoff length")
	}
	for i, s := range p.InCallBackoffSeconds {
		if inCallBackoff[i] != secs(s) {
			t.Fatalf("backoff[%d] = %v, golden %v s", i, inCallBackoff[i], s)
		}
	}
	if RetryAfterCap != secs(p.RetryAfterCapSeconds) {
		t.Fatalf("cap %v", RetryAfterCap)
	}
	// the sign-up gift: Go's handler-ledger default retry is the golden's (3 attempts, 1 s then 2 s)
	if p.SignupGiftAttempts != 3 || len(p.SignupGiftBackoffSeconds) != 2 || p.SignupGiftBackoffSeconds[0] != 1 ||
		p.SignupGiftBackoffSeconds[1] != 2 {
		t.Fatalf("signup gift policy %+v", p)
	}
	for _, v := range p.WaitVectors {
		var ra time.Duration
		if v.RetryAfter != nil {
			ra, _ = ParseRetryAfter(*v.RetryAfter, time.Now())
		}
		if got, want := RetryWait(v.Retry, ra), secs(v.WaitSeconds); got != want {
			t.Errorf("wait vector %+v: got %v want %v", v, got, want)
		}
	}
}

func TestGolden_UsageBodyVerdicts_20261213(t *testing.T) {
	g := loadOutcomesGolden(t)
	if len(g.UsageBody.Cases) < 10 {
		t.Fatalf("only %d usage cases", len(g.UsageBody.Cases))
	}
	for _, c := range g.UsageBody.Cases {
		in := RecordUsageRequest{OrgID: "org-1", UserID: "u-1", ToolID: "svc", SessionID: "s-1",
			Cost: c["cost"], PlatformFee: c["platform_fee"], Timestamp: c["timestamp"]}
		if ct, ok := c["compute_time"]; ok {
			f, err := strconv.ParseFloat(ct, 64)
			if err != nil {
				t.Fatal(err)
			}
			in.ComputeTime = f
		}
		want := ""
		if c["verdict"] == "refuse" {
			want = c["reason"]
		}
		if got := UsageRowRefusal(in); got != want {
			t.Errorf("%s: got %q want %q", c["name"], got, want)
		}
	}
}

// Forms Python's fromisoformat accepts beyond the golden cases: Go never refuses them (a false refusal would
// lose a row billing accepts).
func TestUsageTimestampFormsBillingAccepts_20261213(t *testing.T) {
	for _, ts := range []string{"2026-12-13 10:00:00", "2026-12-13T10:00", "2026-12-13T10", "2026-12-13T10:00:00,5Z",
		"2026-12-13T10:00:00+0530", "2026-12-13T10:00:00-07", "20261213T100000", "2026-W50-1"} {
		in := RecordUsageRequest{Cost: "0", PlatformFee: "0", Timestamp: ts}
		if r := UsageRowRefusal(in); r != "" {
			t.Errorf("%q refused (%s); billing accepts it", ts, r)
		}
	}
}

// ---------------------------------------------------------------- the waits and the v0.3.3 API

func scripted(t *testing.T, answers ...answer) (*Client, *script, *[]time.Duration) {
	t.Helper()
	c, s := scriptedServer(t, answers...)
	var waits []time.Duration
	c.SetRetrySleep(func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	})
	return c, s, &waits
}

func TestRetryWaitsHonourRetryAfterCapped_20261213(t *testing.T) {
	c, s, waits := scripted(t,
		answer{503, coded("SERVICE_UNAVAILABLE"), "1"},
		answer{503, coded("SERVICE_UNAVAILABLE"), "30"},
		answer{200, `{"status":"refunded"}`, ""})
	if got := c.RefundReservationOutcome(context.Background(), "org-1", "r1", ""); got != RefundRefunded || s.calls() != 3 {
		t.Fatalf("got %s calls=%d", got, s.calls())
	}
	if len(*waits) != 2 || (*waits)[0] != time.Second || (*waits)[1] != RetryAfterCap {
		t.Fatalf("waits %v — want Retry-After 1 s, then 30 s capped at %v", *waits, RetryAfterCap)
	}
}

func TestRetryStopsWhenTheContextEnds_20261213(t *testing.T) {
	c, s := scriptedServer(t, answer{503, coded("SERVICE_UNAVAILABLE"), ""}, answer{200, `{"status":"refunded"}`, ""})
	ctx, cancel := context.WithCancel(context.Background())
	c.SetRetrySleep(func(context.Context, time.Duration) error {
		cancel()
		return context.Canceled
	})
	if got := c.RefundReservationOutcome(ctx, "org-1", "r1", ""); got != RefundFailed || s.calls() != 1 {
		t.Fatalf("got %s calls=%d — a cancelled wait must stop the retries", got, s.calls())
	}
}

func TestHTTPErrorCarriesRetryAfter_20261213(t *testing.T) {
	c, _, _ := scripted(t, answer{503, coded("SERVICE_UNAVAILABLE"), "5"})
	_, err := c.GetBalance(context.Background(), "org-1")
	var he *httpx.Error
	if !errors.As(err, &he) || he.RetryAfter() != 5*time.Second || he.RetryAfterHeader != "5" {
		t.Fatalf("err=%v", err)
	}
	for v, want := range map[string]time.Duration{"": 0, "soon": 0, "-3": 0, "0": 0, "2": 2 * time.Second} {
		if got := httpx.ParseRetryAfter(v, time.Now()); got != want {
			t.Errorf("ParseRetryAfter(%q) = %v want %v", v, got, want)
		}
	}
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	if got := httpx.ParseRetryAfter("Sun, 13 Dec 2026 10:00:03 GMT", now); got != 3*time.Second {
		t.Errorf("HTTP-date Retry-After: %v", got)
	}
}
