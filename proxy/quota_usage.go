package proxy

import (
	"context"
	"math"
	"net/http"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
)

// Where the protocol doesn't declare precision, pool whole-point readings
// conservatively. Never infer a fractional debit from a rounded plateau.
func quotaReadingPrecision(pp float64) float64 {
	if math.Trunc(pp) == pp {
		return 1
	}
	return 0
}

// A reused socket and a delayed HTTP response retain the original
// credential. SentAt is observation metadata, not part of its identity.
func staleQuotaFeedback(store *auth.Store, a *auth.Account, ref database.QuotaRef) bool {
	if !store.QuotaPaced() || ref.Source == "" {
		return false
	}
	ref.SentAt = time.Time{}
	return ref != auth.QuotaAccountRef(a)
}

// Keep source facts separate from the legacy fallbacks (notably a missing
// reset being replaced by now+period and a sibling carried from an older read).
func observeCodexHeaders(store *auth.Store, a *auth.Account, resp *http.Response, obs codexUsageHeaderObservation, at time.Time, source string, ref database.QuotaRef) {
	o := store.QuotaObserver()
	if o == nil {
		return
	}
	if source == "" {
		// wsrelay.websocketResponseToHTTP synthesizes a URL-less GET for a
		// successful socket turn. Its headers belong to the original handshake,
		// even after the socket is reused. Only frames describe this turn.
		// Real HTTP responses (including GETs) retain their request URL.
		if req := resp.Request; req != nil && req.Method == http.MethodGet && req.URL == nil &&
			resp.StatusCode == http.StatusOK && resp.Header.Get("Content-Type") == "text/event-stream" {
			return
		}
		source = "http"
		if sent, ok := quotaSentRef(resp); ok {
			ref = sent
		}
	}
	if ref.Source == "" {
		ref = auth.QuotaAccountRef(a)
	}
	if ref.Platform != "codex" || ref.Source != "legacy" {
		return
	}
	observed := at
	// A native server timestamp can prevent delayed HTTP responses from
	// appearing newer than the latest frame. Never use forwarded client headers.
	if source == "http" {
		if d, err := http.ParseTime(resp.Header.Get("Date")); err == nil && !d.After(at.Add(time.Second)) {
			observed = d
		}
	}
	emit := func(w codexWindowUsage, name string) {
		if !w.valid {
			return
		}
		s := auth.QuotaSample{Ref: ref, Window: name, Source: source, ObservedAt: observed, ReceivedAt: o.Now(),
			HasUsage: true, UsedPP: w.usedPct, PrecisionPP: quotaReadingPrecision(w.usedPct), Confidence: 0.8}
		if w.windowMin > 0 && w.windowMin <= 31*24*60 {
			s.Period = time.Duration(w.windowMin * float64(time.Minute))
		}
		if w.hasReset && w.resetSec > 0 && w.resetSec <= 31*24*3600 {
			s.ResetAt = observed.Add(time.Duration(w.resetSec * float64(time.Second)))
		}
		o.RecordObservation(s)
	}
	emit(obs.w5h, auth.QuotaShort)
	emit(obs.w7d, auth.QuotaLong)
}

// Capture provenance before the blocking probe, not from credentials that
// may have changed while it was in flight.
type QuotaProbe struct {
	started time.Time
	ref     database.QuotaRef
}

func BeginQuotaProbe(store *auth.Store, a *auth.Account, at time.Time) QuotaProbe {
	if store.QuotaObserver() == nil && !store.QuotaPaced() {
		return QuotaProbe{}
	}
	return QuotaProbe{started: at, ref: auth.QuotaAccountRef(a)}
}

func observeWhamWindows(store *auth.Store, a *auth.Account, p QuotaProbe, at time.Time, short, long, spark *WhamUsageWindow) {
	o := store.QuotaObserver()
	if o == nil && !store.QuotaPaced() {
		return
	}
	if p.ref.Source == "" {
		p.ref = auth.QuotaAccountRef(a)
	}
	if p.ref.Source != "legacy" || p.ref.Platform != "codex" {
		return
	}
	source := "wham"
	// An explicitly supplied snapshot without a probe start cannot establish
	// that a stable reading was taken after pending work drained.
	if p.started.IsZero() {
		source = "wham_snapshot"
	}
	emit := func(w *WhamUsageWindow, name string) {
		if w == nil {
			return
		}
		s := auth.QuotaSample{Ref: p.ref, Window: name, Source: source, ReceivedAt: at, ProbeStartedAt: p.started,
			HasUsage: !w.missingUsed, UsedPP: w.UsedPercent, PrecisionPP: quotaReadingPrecision(w.UsedPercent), Confidence: 0.95}
		if w.LimitWindowSeconds > 0 && w.LimitWindowSeconds <= 31*24*3600 {
			s.Period = time.Duration(w.LimitWindowSeconds) * time.Second
		}
		if w.ResetAt > 0 || w.ResetAfterSeconds > 0 && w.ResetAfterSeconds <= 31*24*3600 {
			s.ResetAt = whamWindowResetAt(w, at)
		}
		if o != nil {
			o.RecordObservation(s)
		}
		if store.QuotaPaced() && source == "wham" && w.ResetAt > 0 && p.ref == auth.QuotaAccountRef(a) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := store.ObserveQuotaProbe(ctx, s); err != nil {
				store.RecordQuotaDecision(auth.QuotaDecision{Action: "rejected", Reason: admissionReason(err), Stage: "probe", Source: p.ref.Source, AccountID: p.ref.AccountID})
			}
		}
	}
	emit(short, auth.QuotaShort)
	emit(long, auth.QuotaLong)
	emit(spark, auth.QuotaSpark)
}
