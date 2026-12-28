package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/internal/personalipc"
)

// This UI belongs to the private CLI. Never mount it on the admin router.
//
//go:embed dashboard.html
var dashboardPage string

type personalDashboard struct {
	addr, host, file, code, proof string
	opened, paired, busy          atomic.Bool
	step                          atomic.Uint64
	call                          ownerCall
	login                         loginFunc
	// Serialized by busy. A lost ACK never authorizes a second browser
	// grant until this transfer has a confirmed terminal receipt.
	unresolved string
}

type dashboardAction struct {
	Action, ID, Label, Transfer string
	Version                     int64
	Selection                   *int64
}

// Explicit projection. A private reply can include a ticket, client or subject.
type dashboardResult struct {
	Host     string                `json:"host"`
	Accounts []personalipc.Account `json:"accounts,omitempty"`
	Transfer string                `json:"transfer,omitempty"`
	Status   string                `json:"status,omitempty"`
}

func servePersonalDashboard(parent context.Context, o options, w io.Writer) error {
	host, err := auth.LoadOrCreateHostID(o.hostFile)
	if err != nil || !validHost(host) {
		return errInput
	}
	n, err := rand.Int(rand.Reader, big.NewInt(100000000))
	if err != nil {
		return errInput
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return personalipc.ErrChannel
	}
	defer ln.Close()
	d := &personalDashboard{addr: ln.Addr().String(), host: host, file: o.hostFile, code: fmt.Sprintf("%08d", n), proof: rand.Text(), call: personalipc.Call, login: auth.NewPersonalOIDC().BeginAuthorization}
	ctx, cancel := context.WithTimeout(parent, 15*time.Minute)
	server := &http.Server{Handler: d, BaseContext: func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 6 * time.Minute, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 8192}
	defer server.Close()
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- server.Serve(ln) }()
	if openBrowser("http://"+d.addr+"/") != nil {
		return errInput
	}
	fmt.Fprintln(w, "仅在此终端输入刚刚打开的本机窗口中的 8 位确认码。60 秒内有效，按 Ctrl+C 结束。")
	input := make(chan string, 1)
	go func() {
		var code string
		_, _ = fmt.Fscan(io.LimitReader(os.Stdin, 32), &code)
		input <- code
	}()
	select {
	case <-ctx.Done():
		return nil
	case <-done:
		return personalipc.ErrChannel
	case <-time.After(time.Minute):
		return errInput
	case code := <-input:
		if !d.opened.Load() || subtle.ConstantTimeCompare([]byte(code), []byte(d.code)) != 1 {
			return errInput
		}
		d.paired.Store(true)
	}
	select {
	case <-ctx.Done():
		return nil
	case <-done:
		return personalipc.ErrChannel
	}
}

func (d *personalDashboard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || ip != "127.0.0.1" || r.Host != d.addr || r.URL.IsAbs() {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.Method == http.MethodGet && r.RequestURI == "/" && len(r.Header.Values("Origin")) == 0 && d.opened.CompareAndSwap(false, true) {
		nonce := rand.Text()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'; connect-src 'self'; script-src 'nonce-"+nonce+"'; style-src 'nonce-"+nonce+"'")
		_, _ = io.WriteString(w, strings.NewReplacer("__NONCE__", nonce, "__CODE__", d.code, "__SESSION__", d.proof).Replace(dashboardPage))
		return
	}
	for _, name := range []string{"Origin", "Content-Type", "X-Owner-Step", "X-Owner-Session"} {
		if len(r.Header.Values(name)) != 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}
	if r.Method != http.MethodPost || r.RequestURI != "/manage" || r.Header.Get("Content-Type") != "application/json" ||
		r.Header.Get("Origin") != "http://"+d.addr || !d.opened.Load() ||
		subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Owner-Session")), []byte(d.proof)) != 1 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if !d.paired.Load() {
		w.WriteHeader(http.StatusTooEarly)
		return
	}
	if !d.busy.CompareAndSwap(false, true) {
		w.WriteHeader(http.StatusConflict)
		return
	}
	defer d.busy.Store(false)
	if strconv.FormatUint(d.step.Load()+1, 10) != r.Header.Get("X-Owner-Step") {
		w.WriteHeader(http.StatusConflict)
		return
	}
	d.step.Add(1)
	var a dashboardAction
	if personalipc.Decode(http.MaxBytesReader(w, r.Body, 2048), &a) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	result, err := d.execute(r.Context(), a)
	if err != nil {
		if errors.Is(err, errInput) {
			w.WriteHeader(http.StatusBadRequest)
		} else {
			w.WriteHeader(http.StatusConflict)
		}
		return
	}
	result.Host = d.host
	h.Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

func (d *personalDashboard) execute(ctx context.Context, a dashboardAction) (dashboardResult, error) {
	var result dashboardResult
	if (a.Selection != nil) != (a.Action == "select") {
		return result, errInput
	}
	switch a.Action {
	case "login", "reauth":
		if d.unresolved != "" {
			return dashboardResult{Transfer: d.unresolved, Status: "unknown"}, nil
		}
		if a.Transfer != "" {
			return result, errInput
		}
		args := []string{a.Action, "-host-file", d.file, "-label", a.Label, "-id", a.ID, "-version", strconv.FormatInt(a.Version, 10)}
		opts, err := parse(args)
		if err != nil {
			return result, errInput
		}
		// Capture the non-secret transfer ID from begin, never the offer itself.
		call := func(ctx context.Context, in personalipc.Request) (personalipc.Reply, error) {
			reply, e := d.call(ctx, in)
			if e == nil && in.Action == "begin" && reply.Ticket != nil && personalipc.ValidID(reply.Ticket.ID) {
				result.Transfer = reply.Ticket.ID
			}
			return reply, e
		}
		if err = authorize(ctx, opts, call, d.login, openBrowser, io.Discard); err != nil {
			if !errors.Is(err, errPending) {
				return dashboardResult{}, err
			}
			result.Status = "unknown"
			d.unresolved = result.Transfer
		} else {
			result.Status = "committed"
		}
		return result, nil
	case "list", "select", "disable", "signout", "status":
	default:
		return result, errInput
	}
	in := personalipc.Request{Action: a.Action, RegistrationID: a.ID, Label: a.Label, Version: a.Version, TransferID: a.Transfer}
	if a.Selection != nil {
		in.SelectionVersion = *a.Selection
	}
	if !in.Valid() {
		return result, errInput
	}
	out, err := d.call(ctx, in)
	if err != nil {
		return result, err
	}
	switch in.Action {
	case "list":
		result.Accounts = out.Accounts
	case "status":
		if !validReceipt(out, in.TransferID) {
			return result, errPending
		}
		result.Status = out.Receipt.Status
		result.Transfer = in.TransferID
		if in.TransferID == d.unresolved && result.Status != "pending" {
			d.unresolved = ""
		}
	case "signout":
		result.Status = "unconfirmed"
		if out.Notice == "已确认撤销并清除本地会话。" {
			result.Status = "revoked"
		}
	}
	return result, nil
}
