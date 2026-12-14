package quota

// v0.3.3 pin (ticket 20261213_consumer_compatibility, audit rows G-5 / test 8): the outbox settler reads every row of
// the shared golden's "settle" route the way the golden says — in particular billing's Dec 2026 409
// CONCURRENT_MODIFICATION ("Concurrent settlement conflict; retry request") is RETRIED (ErrSettleRefused409 → retry),
// never acked, never voided. Same rows as the Python LifecycleEmitter._try_settle test. Green on v0.3.2 too (a pin).

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/ab0t-com/ab0t-quota-go/internal/httpx"
	"github.com/ab0t-com/ab0t-quota-go/outbox"
)

func TestSettleGoldenRowsAreHowTheSettlerReadsBilling_20261213(t *testing.T) {
	raw, err := os.ReadFile("../testdata/billing_error_outcomes_golden_20261213.json")
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Routes map[string]struct {
			Rows []struct {
				Status  int     `json:"status"`
				Code    *string `json:"code"`
				Outcome string  `json:"outcome"`
			} `json:"rows"`
		} `json:"routes"`
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	rows := g.Routes["settle"].Rows
	if len(rows) < 4 {
		t.Fatalf("settle rows: %d", len(rows))
	}
	for _, r := range rows {
		body := `{"detail":"static"}`
		if r.Code != nil {
			body = fmt.Sprintf(`{"detail":"static","code":%q}`, *r.Code)
		}
		got := classifySettleError(&httpx.Error{Status: r.Status, Body: body})
		switch r.Outcome {
		case "retry":
			if errors.Is(got, outbox.ErrSettlePermanent) {
				t.Errorf("%d %v: %v — golden says retry (a permanent outcome VOIDS the money event)", r.Status, r.Code, got)
			}
		case "unsettleable":
			if !errors.Is(got, outbox.ErrSettlePermanent) {
				t.Errorf("%d %v: %v — golden says unsettleable", r.Status, r.Code, got)
			}
		default:
			t.Fatalf("unknown settle outcome %q", r.Outcome)
		}
	}
	// the new billing answer, by name: a lost settle race is the ambiguous-409 retry path
	cm := classifySettleError(&httpx.Error{Status: 409,
		Body: `{"detail":"Concurrent settlement conflict; retry request","code":"CONCURRENT_MODIFICATION"}`})
	if !errors.Is(cm, outbox.ErrSettleRefused409) {
		t.Fatalf("409 CONCURRENT_MODIFICATION → %v, want ErrSettleRefused409 (retried, never acked)", cm)
	}
}
