package clearing

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

var (
	ErrShareDisputed      = errors.New("share already has an open dispute")
	ErrHoldExceedsPayable = errors.New("disputed amount exceeds the share's posted payable")
)

// Dispute withholds cents of one journey's carrier share from disbursement.
// The durable record never changes a frozen posting; the withheld remainder
// is derived from the cycle history.
type Dispute struct {
	ID         string     `json:"id"`
	JourneyID  string     `json:"journey_id"`
	Carrier    string     `json:"carrier"`
	Amount     int64      `json:"amount"`
	AfterCycle string     `json:"after_cycle"` // last closed cycle when opened, "" before the first close
	OpenedAt   time.Time  `json:"opened_at"`
	Released   bool       `json:"released"`
	Returned   int64      `json:"returned"`
	ReleasedAt *time.Time `json:"released_at,omitempty"`
}

// Remaining derives the dispute's still-withheld cents. Negative adjustments
// frozen after the dispute opened reduce the hold, never below zero, so a
// clawback consumes withheld cents before disbursable ones. A release fixes
// the remainder as Returned.
func (d Dispute) Remaining(history []Snapshot) int64 {
	if d.Released {
		return d.Returned
	}
	remaining := d.Amount
	for _, snapshot := range history {
		if snapshot.Cycle <= d.AfterCycle {
			continue
		}
		for _, p := range snapshot.Postings {
			if p.JourneyID != d.JourneyID {
				continue
			}
			if delta := p.Delta[d.Carrier]; delta < 0 {
				if remaining += delta; remaining < 0 {
					remaining = 0
				}
			}
		}
	}
	return remaining
}

// Held reports the cents currently kept back from disbursement.
func (d Dispute) Held(history []Snapshot) int64 {
	if d.Released {
		return 0
	}
	return d.Remaining(history)
}

// ValidateOpen checks a new dispute against frozen payables and open disputes.
func (d Dispute) ValidateOpen(history []Snapshot, disputes []Dispute) error {
	for _, other := range disputes {
		if !other.Released && other.JourneyID == d.JourneyID && other.Carrier == d.Carrier {
			return fmt.Errorf("%w: %s/%s", ErrShareDisputed, d.JourneyID, d.Carrier)
		}
	}
	posted := cumulative(history)[d.JourneyID].paid[d.Carrier]
	if d.Amount > posted {
		return fmt.Errorf("%w: %s/%s posted %d", ErrHoldExceedsPayable, d.JourneyID, d.Carrier, posted)
	}
	return nil
}

// ShareBalance splits one journey's carrier share into payable and disbursable.
type ShareBalance struct {
	JourneyID   string `json:"journey_id"`
	Carrier     string `json:"carrier"`
	Posted      int64  `json:"posted"`
	Held        int64  `json:"held"`
	Disbursable int64  `json:"disbursable"`
}

// Disbursement separates frozen payables from the cents currently disbursable.
type Disbursement struct {
	Shares      []ShareBalance `json:"shares"`
	Payable     Allocation     `json:"payable"`
	Held        Allocation     `json:"held"`
	Disbursable Allocation     `json:"disbursable"`
}

// Disburse derives the disbursable view: an open dispute withholds only its
// own journey's carrier share, and a share's disbursable cents never drop
// below zero.
func Disburse(history []Snapshot, disputes []Dispute) Disbursement {
	posted := cumulative(history)
	held := make(map[string]Allocation)
	for _, d := range disputes {
		amount := d.Held(history)
		if amount == 0 {
			continue
		}
		share := held[d.JourneyID]
		if share == nil {
			share = make(Allocation)
			held[d.JourneyID] = share
		}
		share[d.Carrier] += amount
	}
	view := Disbursement{
		Shares: []ShareBalance{}, Payable: make(Allocation),
		Held: make(Allocation), Disbursable: make(Allocation),
	}
	seen := make(map[string]bool)
	share := func(journey, carrier string) {
		key := journey + "\x00" + carrier
		if seen[key] {
			return
		}
		seen[key] = true
		p, h := posted[journey].paid[carrier], held[journey][carrier]
		disbursable := p - h
		if disbursable < 0 {
			disbursable = 0
		}
		if p == 0 && h == 0 {
			return
		}
		view.Shares = append(view.Shares, ShareBalance{
			JourneyID: journey, Carrier: carrier,
			Posted: p, Held: h, Disbursable: disbursable,
		})
		view.Payable[carrier] += p
		view.Held[carrier] += h
		view.Disbursable[carrier] += disbursable
	}
	for journey, e := range posted {
		for carrier := range e.paid {
			share(journey, carrier)
		}
	}
	for journey, carriers := range held {
		for carrier := range carriers {
			share(journey, carrier)
		}
	}
	slices.SortFunc(view.Shares, func(a, b ShareBalance) int {
		if c := strings.Compare(a.JourneyID, b.JourneyID); c != 0 {
			return c
		}
		return strings.Compare(a.Carrier, b.Carrier)
	})
	for _, totals := range []Allocation{view.Payable, view.Held, view.Disbursable} {
		for carrier, amount := range totals {
			if amount == 0 {
				delete(totals, carrier)
			}
		}
	}
	return view
}
