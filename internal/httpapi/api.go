// Package httpapi exposes the operating desk and clearing desk endpoints.
package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"time"

	"fareweave/internal/catalog"
	"fareweave/internal/clearing"
	"fareweave/internal/events"
	"fareweave/internal/journey"
	"fareweave/internal/ledger"
)

type API struct {
	store *ledger.Store
	now   func() time.Time
}

func New(store *ledger.Store, now func() time.Time) http.Handler {
	a := &API{store: store, now: now}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		write(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /catalog", a.getCatalog)
	mux.HandleFunc("PUT /catalog/aliases", a.putAlias)
	mux.HandleFunc("PUT /catalog/runs", a.putRun)
	mux.HandleFunc("POST /taps", a.addTap)
	mux.HandleFunc("GET /taps/{id}", a.getTap)
	mux.HandleFunc("GET /journeys/{card}", a.journeys)
	mux.HandleFunc("GET /cycles", a.cycles)
	mux.HandleFunc("GET /cycles/{cycle}/preview", a.preview)
	mux.HandleFunc("POST /cycles/{cycle}/close", a.closeCycle)
	mux.HandleFunc("GET /cycles/{cycle}", a.closedCycle)
	mux.HandleFunc("GET /cycles/{cycle}/reconciliation", a.reconciliation)
	mux.HandleFunc("POST /disputes", a.openDispute)
	mux.HandleFunc("GET /disputes", a.listDisputes)
	mux.HandleFunc("GET /disputes/{id}", a.getDispute)
	mux.HandleFunc("POST /disputes/{id}/release", a.releaseDispute)
	mux.HandleFunc("GET /disbursements", a.disbursements)
	return mux
}

type problem struct {
	status int
	detail string
}

func (e problem) Error() string { return e.detail }

func reject(w http.ResponseWriter, err error) {
	var p problem
	if errors.As(err, &p) {
		write(w, p.status, map[string]string{"error": p.detail})
		return
	}
	log.Printf("request failed: %v", err)
	write(w, http.StatusInternalServerError, map[string]string{"error": "ledger operation failed"})
}

func write(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		log.Printf("write response: %v", err)
	}
}

func decode(w http.ResponseWriter, r *http.Request, value any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(value); err != nil {
		reject(w, problem{http.StatusBadRequest, err.Error()})
		return false
	}
	if err := d.Decode(new(any)); err != io.EOF {
		reject(w, problem{http.StatusBadRequest, "expected exactly one JSON value"})
		return false
	}
	return true
}

func (a *API) read(w http.ResponseWriter) (ledger.State, bool) {
	s, err := a.store.Read()
	if err != nil {
		reject(w, err)
	}
	return s, err == nil
}

func (a *API) update(w http.ResponseWriter, fn func(*ledger.State) (bool, error)) bool {
	if err := a.store.Update(fn); err != nil {
		reject(w, err)
		return false
	}
	return true
}

func (a *API) getCatalog(w http.ResponseWriter, _ *http.Request) {
	if s, ok := a.read(w); ok {
		write(w, http.StatusOK, s.Catalog)
	}
}

func (a *API) putAlias(w http.ResponseWriter, r *http.Request) {
	var alias catalog.Alias
	if !decode(w, r, &alias) {
		return
	}
	if a.update(w, func(s *ledger.State) (bool, error) {
		if err := s.Catalog.PutAlias(alias); err != nil {
			return false, problem{http.StatusBadRequest, err.Error()}
		}
		return true, nil
	}) {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *API) putRun(w http.ResponseWriter, r *http.Request) {
	var run catalog.Run
	if !decode(w, r, &run) {
		return
	}
	if a.update(w, func(s *ledger.State) (bool, error) {
		if err := s.Catalog.PutRun(run); err != nil {
			return false, problem{http.StatusBadRequest, err.Error()}
		}
		return true, nil
	}) {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *API) addTap(w http.ResponseWriter, r *http.Request) {
	var tap events.Tap
	if !decode(w, r, &tap) {
		return
	}
	if err := tap.Validate(); err != nil {
		reject(w, problem{http.StatusBadRequest, err.Error()})
		return
	}
	var assignment events.Assignment
	var added bool
	if !a.update(w, func(s *ledger.State) (bool, error) {
		var err error
		added, err = events.Add(s.Taps, tap)
		if err != nil {
			return false, problem{http.StatusConflict, err.Error()}
		}
		assignment = events.Assign(s.Catalog, s.Taps[tap.ID])
		return added, nil
	}) {
		return
	}
	status := http.StatusOK
	if added {
		status = http.StatusCreated
	}
	write(w, status, assignment)
}

func (a *API) getTap(w http.ResponseWriter, r *http.Request) {
	s, ok := a.read(w)
	if !ok {
		return
	}
	tap, found := s.Taps[r.PathValue("id")]
	if !found {
		reject(w, problem{http.StatusNotFound, "tap not found"})
		return
	}
	write(w, http.StatusOK, events.Assign(s.Catalog, tap))
}

func (a *API) journeys(w http.ResponseWriter, r *http.Request) {
	if s, ok := a.read(w); ok {
		rows := events.Ordered(s.Catalog, s.Taps, r.PathValue("card"))
		write(w, http.StatusOK, journey.Build(rows))
	}
}

func (a *API) cycles(w http.ResponseWriter, _ *http.Request) {
	s, ok := a.read(w)
	if !ok {
		return
	}
	closed := make([]string, 0, len(s.Closed))
	for _, snapshot := range s.Closed {
		closed = append(closed, snapshot.Cycle)
	}
	write(w, http.StatusOK, struct {
		Open     string   `json:"open"`
		Closed   []string `json:"closed"`
		Revision uint64   `json:"revision"`
	}{clearing.OpenCycle(s.FirstCycle, s.Closed), closed, s.Revision})
}

func cycleOf(w http.ResponseWriter, r *http.Request) (string, bool) {
	cycle := r.PathValue("cycle")
	if !clearing.ValidCycle(cycle) {
		reject(w, problem{http.StatusBadRequest, "cycle must be YYYY-MM"})
		return "", false
	}
	return cycle, true
}

func buildReport(s ledger.State, cycle string) (clearing.Report, error) {
	rows := events.Ordered(s.Catalog, s.Taps, "")
	report, err := clearing.Preview(s.FirstCycle, cycle, s.Revision, rows, s.Closed)
	if errors.Is(err, clearing.ErrOutOfSequence) {
		return report, problem{http.StatusConflict, err.Error()}
	}
	return report, err
}

func (a *API) preview(w http.ResponseWriter, r *http.Request) {
	cycle, valid := cycleOf(w, r)
	if !valid {
		return
	}
	s, ok := a.read(w)
	if !ok {
		return
	}
	report, err := buildReport(s, cycle)
	if err != nil {
		reject(w, err)
		return
	}
	write(w, http.StatusOK, report)
}

func (a *API) closeCycle(w http.ResponseWriter, r *http.Request) {
	cycle, valid := cycleOf(w, r)
	if !valid {
		return
	}
	var snapshot clearing.Snapshot
	if a.update(w, func(s *ledger.State) (bool, error) {
		if i := findCycle(s.Closed, cycle); i >= 0 {
			snapshot = s.Closed[i]
			return false, nil
		}
		report, err := buildReport(*s, cycle)
		if err != nil {
			return false, err
		}
		snapshot = clearing.Snapshot{Report: report, ClosedAt: a.now().UTC()}
		s.Closed = append(s.Closed, snapshot)
		return true, nil
	}) {
		write(w, http.StatusOK, snapshot)
	}
}

func findCycle(closed []clearing.Snapshot, cycle string) int {
	return slices.IndexFunc(closed, func(snapshot clearing.Snapshot) bool { return snapshot.Cycle == cycle })
}

func (a *API) getClosed(w http.ResponseWriter, r *http.Request) (ledger.State, int) {
	cycle, valid := cycleOf(w, r)
	if !valid {
		return ledger.State{}, -1
	}
	s, ok := a.read(w)
	if !ok {
		return ledger.State{}, -1
	}
	i := findCycle(s.Closed, cycle)
	if i < 0 {
		reject(w, problem{http.StatusNotFound, "closed cycle not found"})
	}
	return s, i
}

func (a *API) closedCycle(w http.ResponseWriter, r *http.Request) {
	if s, i := a.getClosed(w, r); i >= 0 {
		write(w, http.StatusOK, s.Closed[i])
	}
}

func (a *API) reconciliation(w http.ResponseWriter, r *http.Request) {
	if s, i := a.getClosed(w, r); i >= 0 {
		write(w, http.StatusOK, clearing.Reconcile(s.Closed[:i+1]))
	}
}

// disputeView presents a durable dispute record with its derived remainder.
type disputeView struct {
	clearing.Dispute
	Remaining int64  `json:"remaining"`
	Held      int64  `json:"held"`
	Status    string `json:"status"`
}

func viewOf(d clearing.Dispute, history []clearing.Snapshot) disputeView {
	v := disputeView{Dispute: d, Remaining: d.Remaining(history), Status: "open"}
	if d.Released {
		v.Status = "released"
	} else {
		v.Held = v.Remaining
	}
	return v
}

func (a *API) openDispute(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID        string `json:"id"`
		JourneyID string `json:"journey_id"`
		Carrier   string `json:"carrier"`
		Amount    int64  `json:"amount"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.ID == "" || body.JourneyID == "" || body.Carrier == "" || body.Amount < 1 {
		reject(w, problem{http.StatusBadRequest, "dispute requires id, journey, carrier and a positive amount"})
		return
	}
	var dispute clearing.Dispute
	var history []clearing.Snapshot
	created := false
	if !a.update(w, func(s *ledger.State) (bool, error) {
		history = s.Closed
		for _, existing := range s.Disputes {
			if existing.ID != body.ID {
				continue
			}
			if existing.JourneyID != body.JourneyID || existing.Carrier != body.Carrier ||
				existing.Amount != body.Amount {
				return false, problem{http.StatusConflict, "dispute " + body.ID + " conflicts with the stored record"}
			}
			dispute = existing
			return false, nil
		}
		after := ""
		if len(s.Closed) > 0 {
			after = s.Closed[len(s.Closed)-1].Cycle
		}
		dispute = clearing.Dispute{
			ID: body.ID, JourneyID: body.JourneyID, Carrier: body.Carrier,
			Amount: body.Amount, AfterCycle: after, OpenedAt: a.now().UTC(),
		}
		if err := dispute.ValidateOpen(s.Closed, s.Disputes); err != nil {
			return false, problem{http.StatusConflict, err.Error()}
		}
		s.Disputes = append(s.Disputes, dispute)
		created = true
		return true, nil
	}) {
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	write(w, status, viewOf(dispute, history))
}

func (a *API) listDisputes(w http.ResponseWriter, _ *http.Request) {
	s, ok := a.read(w)
	if !ok {
		return
	}
	views := make([]disputeView, 0, len(s.Disputes))
	for _, d := range s.Disputes {
		views = append(views, viewOf(d, s.Closed))
	}
	write(w, http.StatusOK, views)
}

func (a *API) getDispute(w http.ResponseWriter, r *http.Request) {
	s, ok := a.read(w)
	if !ok {
		return
	}
	for _, d := range s.Disputes {
		if d.ID == r.PathValue("id") {
			write(w, http.StatusOK, viewOf(d, s.Closed))
			return
		}
	}
	reject(w, problem{http.StatusNotFound, "dispute not found"})
}

// releaseDispute returns the dispute's remaining hold to disbursable. The
// retry of a completed release answers the original receipt and changes
// nothing, so frozen postings are never touched.
func (a *API) releaseDispute(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var dispute clearing.Dispute
	var history []clearing.Snapshot
	if !a.update(w, func(s *ledger.State) (bool, error) {
		history = s.Closed
		for i, d := range s.Disputes {
			if d.ID != id {
				continue
			}
			if d.Released {
				dispute = d
				return false, nil
			}
			d.Returned = d.Remaining(s.Closed)
			d.Released = true
			now := a.now().UTC()
			d.ReleasedAt = &now
			s.Disputes[i] = d
			dispute = d
			return true, nil
		}
		return false, problem{http.StatusNotFound, "dispute not found"}
	}) {
		return
	}
	write(w, http.StatusOK, viewOf(dispute, history))
}

func (a *API) disbursements(w http.ResponseWriter, _ *http.Request) {
	if s, ok := a.read(w); ok {
		write(w, http.StatusOK, clearing.Disburse(s.Closed, s.Disputes))
	}
}
