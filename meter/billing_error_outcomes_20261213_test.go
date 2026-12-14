package meter_test

// v0.3.3 (ticket 20261213_consumer_compatibility, audit rows G-1 / G-4) — the meter with the REAL billing client:
//   * a reserve whose first attempt timed out (504, still running) meets 409 IDEMPOTENCY_IN_PROGRESS on the meter's
//     retry; the client repeats it with the same request_id and billing returns the one reservation (RED on v0.3.2:
//     the launch failed while the first attempt's hold could land);
//   * Abort right after the reserve meets billing's index-lag 503 on /refund; the client repeats it and the hold is
//     released (RED on v0.3.2: RefundFailed — the hold stranded until it expired).
// Same contract as the Python ab0t-quota 0.7.4 (shared golden testdata/billing_error_outcomes_golden_20261213.json).
// Uses only the v0.3.2 API (run RED before the fix); the client's in-call waits are real (0.1 s).

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/ab0t-com/ab0t-quota-go/billing"
	"github.com/ab0t-com/ab0t-quota-go/mesh"
	"github.com/ab0t-com/ab0t-quota-go/meter"
	"github.com/ab0t-com/ab0t-quota-go/meter/metertest"
)

type step struct {
	status int
	body   string
}

type billingScript struct {
	mu     sync.Mutex
	steps  []step
	paths  []string
	bodies []map[string]any
}

func (s *billingScript) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	m := map[string]any{}
	_ = json.Unmarshal(raw, &m)
	s.paths = append(s.paths, r.Method+" "+r.URL.Path)
	s.bodies = append(s.bodies, m)
	st := step{500, `{"detail":"unexpected extra call"}`}
	if len(s.steps) > 0 {
		st, s.steps = s.steps[0], s.steps[1:]
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(st.status)
	_, _ = io.WriteString(w, st.body)
}

func realClientMeter(t *testing.T, steps ...step) (*meter.Meter, *billingScript) {
	t.Helper()
	s := &billingScript{steps: steps}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	c, err := billing.New(mesh.URLs{Billing: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	f := metertest.New(map[string]string{"org-1": "5"})
	m, err := meter.New(meter.Config{Billing: c, Sink: f, HeartbeatInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	return m, s
}

const reservedBody = `{"reservation_id":"res-1","reserved_amount":"0.26","expires_at":"2026-12-13T11:00:00Z"}`

func TestMeterReserve504ThenInProgressThen200IsOneReservation_20261213(t *testing.T) {
	m, s := realClientMeter(t,
		step{504, `{"detail":"timeout"}`},
		step{409, `{"detail":"static","code":"IDEMPOTENCY_IN_PROGRESS"}`},
		step{200, reservedBody})
	run, err := m.Reserve(context.Background(), in(nil))
	if err != nil || run == nil || run.ReservationID != "res-1" { // RED on v0.3.2: the 409 failed the launch
		t.Fatalf("run=%v err=%v", run, err)
	}
	if len(s.paths) != 3 {
		t.Fatalf("calls=%d", len(s.paths))
	}
	id := s.bodies[0]["request_id"]
	for _, b := range s.bodies {
		if id == nil || id == "" || b["request_id"] != id {
			t.Fatalf("every attempt must carry the same request_id: %v", s.bodies)
		}
	}
}

func TestMeterAbortRightAfterReserveSurvivesTheIndexLag503_20261213(t *testing.T) {
	m, s := realClientMeter(t,
		step{200, reservedBody},
		step{503, `{"detail":"Refund temporarily unavailable; retry request","code":"SERVICE_UNAVAILABLE"}`},
		step{200, `{"status":"refunded","reservation_id":"res-1"}`})
	run, err := m.Reserve(context.Background(), in(nil))
	if err != nil {
		t.Fatal(err)
	}
	out, err := run.Abort(context.Background(), "launch_failed")
	if err != nil || out != billing.RefundRefunded { // RED on v0.3.2: RefundFailed (hold stranded)
		t.Fatalf("out=%s err=%v paths=%v", out, err, s.paths)
	}
	if run.Status() != meter.StatusAborted {
		t.Fatalf("status %s", run.Status())
	}
}
