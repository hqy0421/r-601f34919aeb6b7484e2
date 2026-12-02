package clearing

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func snapshot(cycle string, postings ...Posting) Snapshot {
	return Snapshot{
		Report:   Report{Cycle: cycle, Postings: postings},
		ClosedAt: time.Date(2026, 2, 2, 3, 0, 0, 0, time.UTC),
	}
}

func posting(journey string, delta Allocation) Posting {
	return Posting{JourneyID: journey, Delta: delta}
}

func dispute(amount int64, after string) Dispute {
	return Dispute{ID: "d1", JourneyID: "j1", Carrier: "alder", Amount: amount, AfterCycle: after}
}

func TestRemainingShrinksWithFrozenNegativeAdjustments(t *testing.T) {
	history := []Snapshot{
		snapshot("2026-01", posting("j1", Allocation{"alder": 500})),
		snapshot("2026-02",
			posting("j1", Allocation{"alder": -167, "birch": 167}),
			posting("j2", Allocation{"alder": -40}),
		),
		snapshot("2026-03", posting("j1", Allocation{"alder": -50})),
	}
	d := dispute(200, "2026-01")
	// Only j1/alder deltas frozen after 2026-01 count: 200 - 167 - 50.
	if got, want := d.Remaining(history), int64(0); got != want {
		t.Fatalf("remaining after adjustments: %d, want %d", got, want)
	}
	if got, want := d.Remaining(history[:2]), int64(33); got != want {
		t.Fatalf("remaining after first adjustment: %d, want %d", got, want)
	}
	if got, want := d.Remaining(history[:1]), int64(200); got != want {
		t.Fatalf("remaining before adjustments: %d, want %d", got, want)
	}
	// A dispute opened after the adjustments keeps its full amount.
	late := dispute(200, "2026-03")
	if got := late.Remaining(history); got != 200 {
		t.Fatalf("late dispute remaining: %d, want 200", got)
	}
}

func TestRemainingIgnoresPositiveAdjustments(t *testing.T) {
	history := []Snapshot{
		snapshot("2026-01", posting("j1", Allocation{"alder": -100})),
		snapshot("2026-02", posting("j1", Allocation{"alder": 60})),
	}
	d := dispute(150, "")
	if got, want := d.Remaining(history), int64(50); got != want {
		t.Fatalf("remaining: %d, want %d", got, want)
	}
}

func TestValidateOpen(t *testing.T) {
	history := []Snapshot{snapshot("2026-01", posting("j1", Allocation{"alder": 500}))}
	if err := dispute(500, "2026-01").ValidateOpen(history, nil); err != nil {
		t.Fatalf("full share dispute: %v", err)
	}
	if err := dispute(501, "2026-01").ValidateOpen(history, nil); !errors.Is(err, ErrHoldExceedsPayable) {
		t.Fatalf("overdrawn dispute: %v", err)
	}
	other := dispute(10, "2026-01")
	other.JourneyID = "j2"
	if err := other.ValidateOpen(history, nil); !errors.Is(err, ErrHoldExceedsPayable) {
		t.Fatalf("unposted share: %v", err)
	}
	open := dispute(100, "2026-01")
	if err := dispute(100, "2026-01").ValidateOpen(history, []Dispute{open}); !errors.Is(err, ErrShareDisputed) {
		t.Fatalf("second open dispute: %v", err)
	}
	open.Released = true
	if err := dispute(100, "2026-01").ValidateOpen(history, []Dispute{open}); err != nil {
		t.Fatalf("dispute after release: %v", err)
	}
}

func TestDisburseSeparatesPayableFromDisbursable(t *testing.T) {
	history := []Snapshot{
		snapshot("2026-01",
			posting("j1", Allocation{"alder": 500}),
			posting("j2", Allocation{"alder": 300}),
		),
		snapshot("2026-02", posting("j1", Allocation{"alder": -400})),
	}
	// The 200 hold absorbs 200 of the 400 clawback; the rest cuts disbursable.
	d := dispute(200, "2026-01")
	view := Disburse(history, []Dispute{d})
	wantShares := []ShareBalance{
		{JourneyID: "j1", Carrier: "alder", Posted: 100, Held: 0, Disbursable: 100},
		{JourneyID: "j2", Carrier: "alder", Posted: 300, Held: 0, Disbursable: 300},
	}
	if !reflect.DeepEqual(view.Shares, wantShares) {
		t.Fatalf("shares: %+v, want %+v", view.Shares, wantShares)
	}
	if got := view.Disbursable["alder"]; got != 400 {
		t.Fatalf("alder disbursable: %d, want 400", got)
	}

	view = Disburse(history[:1], []Dispute{d})
	if got := view.Held["alder"]; got != 200 {
		t.Fatalf("alder held: %d, want 200", got)
	}
	if got := view.Disbursable["alder"]; got != 600 {
		t.Fatalf("alder disbursable: %d, want 600", got)
	}
	for _, share := range view.Shares {
		if share.JourneyID == "j2" && (share.Held != 0 || share.Disbursable != 300) {
			t.Fatalf("other journey of the carrier must settle in full: %+v", share)
		}
	}

	// A released dispute withholds nothing and reports only what it returned.
	d.Returned = d.Remaining(history)
	d.Released = true
	view = Disburse(history, []Dispute{d})
	if len(view.Held) != 0 || view.Disbursable["alder"] != 400 {
		t.Fatalf("released dispute: %+v", view)
	}
	if got := d.Remaining(history); got != 0 {
		t.Fatalf("released remainder: %d, want 0", got)
	}
}
