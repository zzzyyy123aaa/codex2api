package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/codex2api/database"
	"github.com/codex2api/internal/personalipc"
	"github.com/google/uuid"
)

func dashboardTestRequest(d *personalDashboard, method, url, body string, step int) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, url, strings.NewReader(body))
	r.Host = d.addr
	r.RemoteAddr = "127.0.0.1:50000"
	if method == "POST" {
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "http://"+d.addr)
		r.Header.Set("X-Owner-Session", d.proof)
		r.Header.Set("X-Owner-Step", fmt.Sprint(step))
	}
	w := httptest.NewRecorder()
	d.ServeHTTP(w, r)
	return w
}

func TestPersonalDashboardBoundary(t *testing.T) {
	if _, err := parse([]string{"dashboard"}); err != nil {
		t.Fatal(err)
	}
	if _, err := parse([]string{"dashboard", "-id", uuid.NewString()}); err == nil {
		t.Fatal("extra flags")
	}
	var calls atomic.Int64
	d := &personalDashboard{host: uuid.New().URN(), addr: "127.0.0.1:54321", code: "00013456", proof: "synthetic-proof", call: func(_ context.Context, q personalipc.Request) (personalipc.Reply, error) {
		calls.Add(1)
		return personalipc.Reply{Accounts: []personalipc.Account{{ID: uuid.NewString(), Label: "work"}}, ClientID: "sensitive", Subject: "sensitive", Notice: "sensitive"}, nil
	}}
	const list = `{"action":"list"}`
	for _, url := range []string{"/?code=x", "http://bad.example/", "/manage"} {
		if got := dashboardTestRequest(d, "GET", url, "", 0); got.Code != 403 {
			t.Fatal(url, got.Code)
		}
	}
	page := dashboardTestRequest(d, "GET", "/", "", 0)
	if page.Code != 200 || !strings.Contains(page.Body.String(), d.code) || strings.Contains(page.Body.String(), "__NONCE__") ||
		page.Header().Get("Cache-Control") != "no-store" || !strings.Contains(page.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatal("unsafe initial document")
	}
	if dashboardTestRequest(d, "GET", "/", "", 0).Code != 403 || dashboardTestRequest(d, "POST", "/manage", list, 1).Code != 425 {
		t.Fatal("must pair first and only once")
	}
	d.paired.Store(true)
	for i := 0; i < 5; i++ {
		r := httptest.NewRequest("POST", "/manage", strings.NewReader(list))
		r.Host = d.addr
		r.RemoteAddr = "127.0.0.1:50000"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "http://"+d.addr)
		r.Header.Set("X-Owner-Session", d.proof)
		r.Header.Set("X-Owner-Step", "1")
		switch i {
		case 0:
			r.Host = "localhost"
		case 1:
			r.RemoteAddr = "192.0.2.1:123"
		case 2:
			r.Header.Set("Origin", "null")
		case 3:
			r.Header.Set("X-Owner-Session", "other")
		case 4:
			r.Header.Set("Content-Type", "text/plain")
		}
		w := httptest.NewRecorder()
		d.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatal(i, w.Code)
		}
	}
	for i, body := range []string{`{"action":"begin"}`, `{"action":"list","URL":"x"}`, `{"action":"list","Action":"signout"}`, `{"action":"list","grant":{}}`, `{"action":"select","id":"x"}`, `{"action":"status","transfer":"no"}`, `{"action":"login","label":""}`} {
		if w := dashboardTestRequest(d, "POST", "/manage", body, i+1); w.Code != 400 {
			t.Fatal(i, w.Code)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("unpaired or invalid action reached private channel")
	}
	var group sync.WaitGroup
	var winners atomic.Int64
	for range 32 {
		group.Go(func() {
			got := dashboardTestRequest(d, "POST", "/manage", list, 8)
			if got.Code == 200 {
				winners.Add(1)
				if strings.Contains(got.Body.String(), "sensitive") || !strings.Contains(got.Body.String(), "work") {
					t.Error("invalid projection")
				}
			} else if got.Code != 409 {
				t.Error(got.Code)
			}
		})
	}
	group.Wait()
	if winners.Load() != 1 || calls.Load() != 1 {
		t.Fatal(winners.Load(), calls.Load())
	}
}

func TestPersonalDashboardUnconfirmedTransfer(t *testing.T) {
	id := uuid.NewString()
	status := "pending"
	d := personalDashboard{unresolved: id, call: func(_ context.Context, in personalipc.Request) (personalipc.Reply, error) {
		if in.Action != "status" {
			t.Fatal("repeated grant")
		}
		return personalipc.Reply{Receipt: &database.PersonalReceipt{ID: in.TransferID, Status: status}}, nil
	}}
	for _, check := range []struct {
		id, status string
		resolved   bool
	}{{id, "pending", false}, {uuid.NewString(), "cancelled", false}, {id, "expired", true}} {
		for _, action := range []string{"login", "reauth"} {
			if r, e := d.execute(t.Context(), dashboardAction{Action: action}); e != nil || r.Transfer != id || r.Status != "unknown" {
				t.Fatal("lost pending state")
			}
		}
		status = check.status
		if _, e := d.execute(t.Context(), dashboardAction{Action: "status", Transfer: check.id}); e != nil || (d.unresolved == "") != check.resolved {
			t.Fatal("wrong receipt binding")
		}
	}
}
func TestPersonalDashboardActions(t *testing.T) {
	id := uuid.NewString()
	d := personalDashboard{call: func(_ context.Context, in personalipc.Request) (personalipc.Reply, error) {
		if !in.Valid() || in.RegistrationID != id || in.Version != 5 {
			t.Fatal("lost binding")
		}
		if in.Action == "select" && in.SelectionVersion != 3 {
			t.Fatal("missing selection version")
		}
		return personalipc.Reply{Notice: "untrusted"}, nil
	}}
	v := int64(3)
	for _, action := range []string{"select", "disable", "signout"} {
		a := dashboardAction{Action: action, ID: id, Version: 5}
		if action == "select" {
			a.Selection = &v
		}
		r, e := d.execute(t.Context(), a)
		if e != nil || (action == "signout" && r.Status != "unconfirmed") {
			t.Fatal(action, e, r.Status)
		}
	}
}
