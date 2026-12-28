package auth

import (
	"math"
	"sync"
	"time"

	"github.com/codex2api/database"
)

const SchedulerModeQuotaPaced = "quota_paced"

func Preview(windows []BudgetWindow, costs map[string]int64, limits BudgetLimits, now time.Time) BudgetPreview {
	return database.PreviewBudget(windows, costs, limits, now)
}

// QuotaWeight describes an already eligible account in one priority tier.
// Tie is the affinity hash. It never beats a larger accumulated share.
type QuotaWeight struct {
	ID     int64
	Weight float64
	Tie    uint64
}

// SelectReady returns the winning ID and proposed credits for this layer,
// without mutating any inputs. A soft binding debits the same history as
// a fresh selection. A failed reservation must discard the proposal.
func SelectReady(layer []QuotaWeight, history map[int64]float64, preferred int64) (int64, map[int64]float64) {
	if len(layer) == 0 {
		return 0, nil
	}
	// Large pools use a second weighted round at segment granularity.
	// A segment receives the sum of its eligible members' rates, never
	// the count or the rate of just the first few accounts.
	const segmentSize = 64
	if len(layer) <= segmentSize {
		for _, c := range layer {
			if c.ID <= 0 {
				return 0, nil
			}
		}
		return quotaRound(layer, history, preferred)
	}
	var segments []QuotaWeight
	var preferredSegment int64
	seen := make(map[int64]bool, len(layer))
	for i, member := range layer {
		// Negative keys belong to segment cursors. Check the entire layer
		// before staging any segment, including entries in an unchosen tail.
		if member.ID <= 0 || seen[member.ID] || !(member.Weight > 0) {
			return 0, nil
		}
		seen[member.ID] = true
		if i%segmentSize == 0 {
			segments = append(segments, QuotaWeight{ID: -int64(len(segments) + 1)})
		}
		segment := &segments[len(segments)-1]
		segment.Weight += member.Weight
		segment.Tie = max(segment.Tie, member.Tie)
		if member.ID == preferred {
			preferredSegment = segment.ID
		}
	}
	id, next := quotaRound(segments, history, preferredSegment)
	if id == 0 {
		return 0, nil
	}
	start := int(-id-1) * segmentSize
	chosen, entries := quotaRound(layer[start:min(start+segmentSize, len(layer))], history, preferred)
	if chosen == 0 {
		return 0, nil
	}
	for key, v := range entries {
		next[key] = v
	}
	return chosen, next
}

func quotaRound(layer []QuotaWeight, history map[int64]float64, preferred int64) (int64, map[int64]float64) {
	var total float64
	for _, c := range layer {
		if c.ID == 0 || !(c.Weight > 0) {
			return 0, nil
		}
		total += c.Weight
	}
	if math.IsInf(total, 0) || total == 0 {
		return 0, nil
	}
	next := make(map[int64]float64, len(layer))
	var winner QuotaWeight
	for _, c := range layer {
		if _, exists := next[c.ID]; exists {
			return 0, nil
		}
		value := max(-total, min(total, history[c.ID])) + c.Weight
		next[c.ID] = value
		if winner.ID == 0 || c.ID == preferred || winner.ID != preferred &&
			(value > next[winner.ID] || value == next[winner.ID] && c.Tie > winner.Tie) {
			winner = c
		}
	}
	next[winner.ID] -= total
	return winner.ID, next
}

// Proposals are tentative only: share selection across simultaneous
// contenders, then commit the delta only after both reservations succeed.
// No database, selector callback, channel or account lock is under mu.
type quotaPacer struct {
	mu      sync.Mutex
	current map[int64]float64
	staged  map[int64]quotaTentative
}

type quotaTentative struct {
	delta   float64
	pending int
}

func (p *quotaPacer) propose(layer []QuotaWeight, preferred int64) (int64, func(bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current == nil {
		p.current = make(map[int64]float64)
		p.staged = make(map[int64]quotaTentative)
	}
	history := make(map[int64]float64, len(layer))
	for i, c := range layer {
		history[c.ID] = p.current[c.ID] + p.staged[c.ID].delta
		if len(layer) > 64 && i%64 == 0 {
			segment := -int64(i/64 + 1)
			history[segment] = p.current[segment] + p.staged[segment].delta
		}
	}
	// Churn can outlive any single selection, even with continuous traffic.
	// Keep current candidates and proposals that have not finished.
	if len(p.current) > max(4096, (len(history)+len(p.staged))*2) {
		for key := range p.current {
			if _, keep := history[key]; !keep && p.staged[key].pending == 0 {
				delete(p.current, key)
			}
		}
	}
	id, deltas := SelectReady(layer, history, preferred)
	for key, v := range deltas {
		deltas[key] = v - history[key]
		entry := p.staged[key]
		entry.delta += deltas[key]
		entry.pending++
		p.staged[key] = entry
	}
	return id, func(success bool) {
		p.mu.Lock()
		defer p.mu.Unlock()
		for key, delta := range deltas {
			if success {
				p.current[key] += delta
			}
			// Fractional deltas need not sum back to exact zero when
			// concurrent reservations finish in a different order.
			entry := p.staged[key]
			entry.pending--
			if entry.pending == 0 {
				delete(p.staged, key)
			} else {
				entry.delta -= delta
				p.staged[key] = entry
			}
		}
	}
}
