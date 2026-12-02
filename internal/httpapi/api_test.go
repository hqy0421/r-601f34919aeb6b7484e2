package httpapi_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"fareweave/internal/catalog"
	"fareweave/internal/clearing"
	"fareweave/internal/events"
	"fareweave/internal/httpapi"
	"fareweave/internal/journey"
	"fareweave/internal/ledger"
)

type step struct {
	Method string          `json:"method"`
	Path   string          `json:"path"`
	Body   json.RawMessage `json:"body"`
}

func example(t *testing.T) []step {
	t.Helper()
	raw, err := os.ReadFile("../../samples/month-end.json")
	if err != nil {
		t.Fatal(err)
	}
	var steps []step
	if err := json.Unmarshal(raw, &steps); err != nil {
		t.Fatal(err)
	}
	return steps
}

func open(t *testing.T, file string) *ledger.Store {
	t.Helper()
	s, err := ledger.Open(file, "2026-01")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func dispatch(h http.Handler, s step) *httptest.ResponseRecorder {
	got := httptest.NewRecorder()
	h.ServeHTTP(got, httptest.NewRequest(s.Method, s.Path, bytes.NewReader(s.Body)))
	return got
}

func request(t *testing.T, h http.Handler, s step, want int) []byte {
	t.Helper()
	got := dispatch(h, s)
	if got.Code != want {
		t.Fatalf("%s %s: status %d, want %d: %s", s.Method, s.Path, got.Code, want, got.Body)
	}
	return got.Body.Bytes()
}

func parse[T any](t *testing.T, payload []byte) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(payload, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func check[T any](t *testing.T, field string, got, want T) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %#v, want %#v", field, got, want)
	}
}

func fixedNow() time.Time {
	return time.Date(2026, 2, 2, 3, 0, 0, 0, time.UTC)
}

func TestMonthEndLateAlightAndRestart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.json")
	h := httpapi.New(open(t, file), fixedNow)
	steps := example(t)
	for _, s := range steps[:5] {
		request(t, h, s, http.StatusNoContent)
	}
	for _, s := range steps[5:8] {
		request(t, h, s, http.StatusCreated)
	}

	jan := parse[clearing.Report](t, request(t, h, steps[8], http.StatusOK))
	check(t, "January preview", jan.Totals, clearing.Allocation{"alder": 500})
	frozen := request(t, h, steps[9], http.StatusOK)
	check(t, "repeat close", string(request(t, h, steps[9], http.StatusOK)), string(frozen))

	h = httpapi.New(open(t, file), fixedNow)
	late := parse[events.Assignment](t, request(t, h, steps[10], http.StatusCreated))
	check(t, "late tap operating day", late.ServiceDay, "2026-01-31")
	check(t, "late tap position", late.Position, 2)
	request(t, h, steps[10], http.StatusOK)

	built := parse[journey.Result](t, request(t, h, steps[11], http.StatusOK))
	if len(built.Journeys) != 1 || len(built.Journeys[0].Legs) != 2 || len(built.Issues) != 0 {
		t.Fatalf("unexpected journey: %+v", built)
	}
	j := built.Journeys[0]
	check(t, "first tap", j.ID, "north-board")
	check(t, "leg weights", []int{j.Legs[0].Weight, j.Legs[1].Weight}, []int{2, 1})

	feb := parse[clearing.Report](t, request(t, h, steps[12], http.StatusOK))
	wantDelta := clearing.Allocation{"alder": -167, "birch": 167}
	check(t, "February preview", feb.Totals, wantDelta)
	if len(feb.Postings) != 1 {
		t.Fatalf("expected one difference posting: %+v", feb.Postings)
	}
	check(t, "difference origin", feb.Postings[0].OriginCycle, "2026-01")
	check(t, "difference target", feb.Postings[0].Target, clearing.Allocation{"alder": 333, "birch": 167})
	request(t, h, steps[13], http.StatusOK)

	h = httpapi.New(open(t, file), fixedNow)
	check(t, "immutable January", string(request(t, h, steps[14], http.StatusOK)), string(frozen))
	reconciled := parse[clearing.Reconciliation](t, request(t, h, steps[15], http.StatusOK))
	check(t, "February reconciliation", reconciled.Activity, wantDelta)
	check(t, "February opening", reconciled.Opening, clearing.Allocation{"alder": 500})
	check(t, "February closing", reconciled.Closing, clearing.Allocation{"alder": 333, "birch": 167})
	check(t, "February discrepancy", len(reconciled.Difference), 0)
	mar := parse[clearing.Report](t, request(t, h, steps[16], http.StatusOK))
	check(t, "March previously posted", len(mar.Postings), 0)
}

func TestCatalogCorrectionReplaysUnchangedTap(t *testing.T) {
	h := httpapi.New(open(t, filepath.Join(t.TempDir(), "state.json")), fixedNow)
	steps := example(t)
	for _, s := range steps[1:5] {
		request(t, h, s, http.StatusNoContent)
	}
	tap := parse[events.Assignment](t, request(t, h, steps[5], http.StatusCreated))
	check(t, "before correction", tap.Issue, "unknown_stop_code")
	before := parse[clearing.Report](t, request(t, h, steps[8], http.StatusOK))
	check(t, "before correction postings", len(before.Postings), 0)
	request(t, h, steps[0], http.StatusNoContent)
	inspect := step{Method: "GET", Path: "/taps/north-board"}
	corrected := parse[events.Assignment](t, request(t, h, inspect, http.StatusOK))
	check(t, "after correction raw tap", corrected.Tap, tap.Tap)
	check(t, "after correction stop", corrected.Stop, "north")
	run := parse[catalog.Run](t, steps[3].Body)
	run.Carrier = "cedar"
	payload, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	request(t, h, step{Method: "PUT", Path: "/catalog/runs", Body: payload}, http.StatusNoContent)
	after := parse[clearing.Report](t, request(t, h, steps[8], http.StatusOK))
	check(t, "after correction", after.Totals, clearing.Allocation{"cedar": 500})
}

func TestConflictingRetransmissionLeavesOriginal(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.json"))
	h := httpapi.New(s, fixedNow)
	original := example(t)[5]
	stored := request(t, h, original, http.StatusCreated)
	request(t, h, original, http.StatusOK)
	conflict := original
	conflict.Body = json.RawMessage(strings.Replace(string(original.Body), "500", "400", 1))
	request(t, h, conflict, http.StatusConflict)
	check(t, "stored evidence", string(request(t, h, step{Method: "GET", Path: "/taps/north-board"}, http.StatusOK)), string(stored))
	state, err := s.Read()
	if err != nil {
		t.Fatal(err)
	}
	check(t, "one durable mutation", state.Revision, uint64(1))
}

func TestConcurrentCloseIsSingleAndSequential(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.json")
	s := open(t, file)
	h := httpapi.New(s, fixedNow)
	request(t, h, step{Method: "POST", Path: "/cycles/2026-02/close"}, http.StatusConflict)

	closeJan := step{Method: "POST", Path: "/cycles/2026-01/close"}
	var wg sync.WaitGroup
	results := make([]*httptest.ResponseRecorder, 8)
	for i := range results {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			results[index] = dispatch(h, closeJan)
		}(i)
	}
	wg.Wait()
	for _, got := range results {
		check(t, "close status", got.Code, http.StatusOK)
		check(t, "close receipt", got.Body.String(), results[0].Body.String())
	}
	state, err := open(t, file).Read()
	if err != nil {
		t.Fatal(err)
	}
	check(t, "one durable cycle", len(state.Closed), 1)
	check(t, "one durable mutation", state.Revision, uint64(1))
}

type disputeReceipt struct {
	ID         string `json:"id"`
	JourneyID  string `json:"journey_id"`
	Carrier    string `json:"carrier"`
	Amount     int64  `json:"amount"`
	AfterCycle string `json:"after_cycle"`
	Remaining  int64  `json:"remaining"`
	Held       int64  `json:"held"`
	Returned   int64  `json:"returned"`
	Released   bool   `json:"released"`
	Status     string `json:"status"`
}

func revision(t *testing.T, h http.Handler) uint64 {
	t.Helper()
	return parse[struct {
		Revision uint64 `json:"revision"`
	}](t, request(t, h, step{Method: "GET", Path: "/cycles"}, http.StatusOK)).Revision
}

func TestDisputeHoldAdjustmentAndRelease(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.json")
	h := httpapi.New(open(t, file), fixedNow)
	steps := example(t)
	for _, s := range steps[:5] {
		request(t, h, s, http.StatusNoContent)
	}
	// A second alder run and journey: the carrier's other share must still settle.
	request(t, h, step{Method: "PUT", Path: "/catalog/runs", Body: json.RawMessage(`{
		"id": "A-0222", "route": "N9", "carrier": "alder", "vehicle": "N13",
		"start": "2026-02-01T02:00:00+08:00", "end": "2026-02-01T02:40:00+08:00",
		"stops": ["north", "quay", "junction"]}`)}, http.StatusNoContent)
	for _, s := range steps[5:8] {
		request(t, h, s, http.StatusCreated)
	}
	request(t, h, step{Method: "POST", Path: "/taps", Body: json.RawMessage(`{
		"id": "west-board", "card": "demo-7", "run_id": "A-0222", "vehicle": "N13",
		"reader": "N13-front", "code": "dock-n", "at": "2026-02-01T02:10:00+08:00",
		"kind": "board", "paid_cents": 300}`)}, http.StatusCreated)

	jan := parse[clearing.Report](t, request(t, h, steps[8], http.StatusOK))
	check(t, "January payable", jan.Totals, clearing.Allocation{"alder": 800})
	request(t, h, steps[9], http.StatusOK)

	dispute := func(id, journey, carrier string, amount int64) step {
		body, err := json.Marshal(map[string]any{
			"id": id, "journey_id": journey, "carrier": carrier, "amount": amount})
		if err != nil {
			t.Fatal(err)
		}
		return step{Method: "POST", Path: "/disputes", Body: body}
	}
	// Rejections: unknown share, overdrawn share, missing fields.
	request(t, h, dispute("disp-x", "ghost", "alder", 1), http.StatusConflict)
	request(t, h, dispute("disp-x", "west-board", "alder", 301), http.StatusConflict)
	request(t, h, step{Method: "POST", Path: "/disputes", Body: json.RawMessage(
		`{"id":"disp-x","journey_id":"west-board","carrier":"alder","amount":0}`)}, http.StatusBadRequest)

	opened := request(t, h, dispute("disp-1", "north-board", "alder", 200), http.StatusCreated)
	receipt := parse[disputeReceipt](t, opened)
	check(t, "opened remainder", receipt.Remaining, int64(200))
	check(t, "opened held", receipt.Held, int64(200))
	check(t, "opened status", receipt.Status, "open")
	check(t, "opened after cycle", receipt.AfterCycle, "2026-01")
	before := revision(t, h)
	check(t, "identical replay", string(request(t, h, dispute("disp-1", "north-board", "alder", 200), http.StatusOK)), string(opened))
	check(t, "replay leaves revision", revision(t, h), before)
	request(t, h, dispute("disp-1", "north-board", "alder", 250), http.StatusConflict)
	request(t, h, dispute("disp-2", "north-board", "alder", 100), http.StatusConflict)

	view := parse[clearing.Disbursement](t, request(t, h, step{Method: "GET", Path: "/disbursements"}, http.StatusOK))
	check(t, "payable under dispute", view.Payable, clearing.Allocation{"alder": 800})
	check(t, "held under dispute", view.Held, clearing.Allocation{"alder": 200})
	check(t, "disbursable under dispute", view.Disbursable, clearing.Allocation{"alder": 600})
	check(t, "shares under dispute", view.Shares, []clearing.ShareBalance{
		{JourneyID: "north-board", Carrier: "alder", Posted: 500, Held: 200, Disbursable: 300},
		{JourneyID: "west-board", Carrier: "alder", Posted: 300, Held: 0, Disbursable: 300},
	})

	// The late alight moves 167 cents of north-board from alder to birch.
	request(t, h, steps[10], http.StatusCreated)
	request(t, h, steps[13], http.StatusOK)

	h = httpapi.New(open(t, file), fixedNow)
	receipt = parse[disputeReceipt](t, request(t, h, step{Method: "GET", Path: "/disputes/disp-1"}, http.StatusOK))
	check(t, "remainder after negative adjustment", receipt.Remaining, int64(33))
	check(t, "held after negative adjustment", receipt.Held, int64(33))
	view = parse[clearing.Disbursement](t, request(t, h, step{Method: "GET", Path: "/disbursements"}, http.StatusOK))
	check(t, "payable after adjustment", view.Payable, clearing.Allocation{"alder": 633, "birch": 167})
	check(t, "held after adjustment", view.Held, clearing.Allocation{"alder": 33})
	check(t, "disbursable after adjustment", view.Disbursable, clearing.Allocation{"alder": 600, "birch": 167})
	check(t, "shares after adjustment", view.Shares, []clearing.ShareBalance{
		{JourneyID: "north-board", Carrier: "alder", Posted: 333, Held: 33, Disbursable: 300},
		{JourneyID: "north-board", Carrier: "birch", Posted: 167, Held: 0, Disbursable: 167},
		{JourneyID: "west-board", Carrier: "alder", Posted: 300, Held: 0, Disbursable: 300},
	})

	frozenJan := request(t, h, steps[14], http.StatusOK)
	frozenFeb := request(t, h, step{Method: "GET", Path: "/cycles/2026-02"}, http.StatusOK)

	// Release returns only the remaining 33; the 167 consumed by the clawback stays gone.
	released := request(t, h, step{Method: "POST", Path: "/disputes/disp-1/release"}, http.StatusOK)
	receipt = parse[disputeReceipt](t, released)
	check(t, "returned remainder", receipt.Returned, int64(33))
	check(t, "released remainder", receipt.Remaining, int64(33))
	check(t, "released held", receipt.Held, int64(0))
	check(t, "released status", receipt.Status, "released")
	view = parse[clearing.Disbursement](t, request(t, h, step{Method: "GET", Path: "/disbursements"}, http.StatusOK))
	check(t, "held after release", view.Held, clearing.Allocation{})
	check(t, "disbursable after release", view.Disbursable, clearing.Allocation{"alder": 633, "birch": 167})

	before = revision(t, h)
	check(t, "release retry", string(request(t, h, step{Method: "POST", Path: "/disputes/disp-1/release"}, http.StatusOK)), string(released))
	check(t, "retry leaves revision", revision(t, h), before)
	check(t, "frozen January survives release", string(request(t, h, steps[14], http.StatusOK)), string(frozenJan))
	check(t, "frozen February survives release", string(request(t, h, step{Method: "GET", Path: "/cycles/2026-02"}, http.StatusOK)), string(frozenFeb))
	request(t, h, step{Method: "POST", Path: "/disputes/ghost/release"}, http.StatusNotFound)

	// A released share can be disputed again; later adjustments bind the new hold.
	receipt = parse[disputeReceipt](t, request(t, h, dispute("disp-2", "north-board", "alder", 333), http.StatusCreated))
	check(t, "reopened after cycle", receipt.AfterCycle, "2026-02")
	list := parse[[]disputeReceipt](t, request(t, h, step{Method: "GET", Path: "/disputes"}, http.StatusOK))
	if len(list) != 2 || list[0].ID != "disp-1" || list[1].ID != "disp-2" {
		t.Fatalf("dispute list: %+v", list)
	}
	view = parse[clearing.Disbursement](t, request(t, h, step{Method: "GET", Path: "/disbursements"}, http.StatusOK))
	check(t, "disbursable with reopened hold", view.Disbursable, clearing.Allocation{"alder": 300, "birch": 167})
}
