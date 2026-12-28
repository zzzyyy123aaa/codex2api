package proxy

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
)

func TestQuotaGroupRouteWriteFence(t *testing.T) {
	q := newQuotaE2E(t, 3)
	ctx := t.Context()
	limits := q.key.Limits
	limits.NoAffinityGroupIDs = []int64{22}
	if err := q.h.db.UpdateAPIKeyLimits(ctx, q.key.ID, limits); err != nil {
		t.Fatal(err)
	}
	key, err := q.h.db.GetAPIKeyByID(ctx, q.key.ID)
	if err != nil {
		t.Fatal(err)
	}
	q.key = key
	const body = `{"model":"gpt-5.5","input":"fixture","stream":true}`
	const fingerprint = "synthetic-affinity-identifier"
	c, _ := providerContext(ctx, key, body)
	c.Request.Header.Set(downstreamAffinityHeader, fingerprint)
	identity := resolveRequestSessionIdentity(c.Request.Header, []byte(body))
	q.h.recordRoutedArrival(c, identity, "responses", "gpt-5.5", "", len(body))
	turn := c.Request.Context()
	filter := applyAffinityGroupRouting(c, identity, nil)
	account, _, _, err := q.h.nextRetryAccountWithGuard(turn, "", key.ID, newRetryAccountExclusions(), filter, false, auth.SelectionOptions{Model: "gpt-5.5"})
	if err != nil || account != q.a {
		t.Fatal("ungrouped account was not reserved", err)
	}
	// Edit the authoritative membership without updating the in-memory
	// account. The local filter still accepts it when the transport starts.
	if err := q.h.db.SetAccountGroups(ctx, account.ID(), []int64{22}); err != nil {
		t.Fatal(err)
	}
	if !filter(account) {
		t.Fatal("fixture consumed the outbox update")
	}
	client := &http.Client{Transport: mockProvider(func(*http.Request) (*http.Response, error) {
		t.Fatal("stale group decision reached transport")
		return nil, nil
	})}
	account.Mu().RLock()
	wire := CaptureQuotaWireLocked(turn, account)
	account.Mu().RUnlock()
	req := quotaNativeRequest(turn, account)
	req.Body, req.ContentLength, req.GetBody = io.NopCloser(strings.NewReader(body)), int64(len(body)), nil
	resp, err := wire.doHTTP(client, req, account, "", []byte(body))
	q.h.store.Release(account)
	if resp != nil || !IsQuotaAdmissionError(err) {
		t.Fatal("membership change did not block the request", err)
	}
	q.verify(t, 0, 0)
	q.usage(t, 0)
	var raw string
	if err := q.audit.QueryRowContext(ctx, "SELECT request FROM quota_reservation WHERE state='aborted'").Scan(&raw); err != nil ||
		!strings.Contains(raw, `"GroupRoute":"original"`) || strings.Contains(raw, fingerprint) {
		t.Fatal("wrong group classification or fingerprint retained", err)
	}

	// The same account is now valid for a different, un-fingerprinted
	// request. Exercise the real HTTP handler and its own identity parsing.
	account.Mu().Lock()
	account.GroupIDs = []int64{22}
	account.Mu().Unlock()
	q.transport(t, func(*http.Request) (*http.Response, error) { return quotaE2EStream("split"), nil })
	c, w := providerContext(ctx, key, body)
	q.h.Responses(c)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "response.completed") {
		t.Fatalf("split request failed: %d %s", w.Code, w.Body.String())
	}
	for id := range q.sent {
		rec, _, err := q.h.db.QuotaReservationByID(ctx, id)
		if err != nil || rec.GroupRoute != database.QuotaGroupNoAffinity {
			t.Fatal("split request classification missing", err)
		}
	}
	q.usage(t, 1)
	q.verify(t, 1, 1)
}
