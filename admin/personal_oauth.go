package admin

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/cache"
	"github.com/codex2api/database"
	"github.com/codex2api/internal/personalipc"
	"github.com/google/uuid"
)

type personalManager struct {
	vault    *database.PersonalVault
	sessions *auth.PersonalSessions
	cache    cache.TokenCache
	addr     string
	enabled  bool
	verify   func(context.Context, auth.PersonalGrant) error
	audit    func(string, string, string)
}

// Deliberately separate from Gin. No X-Admin-Key, forwarded address,
// downstream API key, or general account-group authority reaches this mux.
// A non-nil channel closes after active owner operations and renewals drain.
func (h *Handler) StartPersonalOAuth(ctx context.Context) (<-chan struct{}, error) {
	enabled := os.Getenv("PERSONAL_OAUTH_ENABLED") == "true"
	cleanup := os.Getenv("PERSONAL_OAUTH_CLEANUP_ONLY") == "true"
	if !enabled && !cleanup {
		return nil, nil
	}
	if (enabled && cleanup) || ctx.Err() != nil {
		return nil, personalipc.ErrChannel
	}
	addr, err := personalipc.Address()
	if err != nil {
		return nil, err
	}
	config, err := personalipc.TLSConfig(true)
	if err != nil {
		return nil, err
	}
	data, err := personalipc.ReadSecret(os.Getenv("PERSONAL_OAUTH_KEYS_FILE"))
	if err != nil {
		return nil, err
	}
	defer clear(data)
	var keys database.PersonalKeys
	if personalipc.Decode(bytes.NewReader(data), &keys) != nil {
		return nil, database.ErrPersonalKey
	}
	hostPath := os.Getenv("PERSONAL_OAUTH_HOST_FILE")
	owner, environment := os.Getenv("PERSONAL_OAUTH_OWNER"), os.Getenv("PERSONAL_OAUTH_ENVIRONMENT")
	if hostPath == "" || owner == "" || environment == "" {
		return nil, personalipc.ErrChannel
	}
	if cleanup {
		if _, err = os.Stat(hostPath); err != nil {
			return nil, personalipc.ErrChannel
		}
	}
	host, err := auth.LoadOrCreateHostID(hostPath)
	if err != nil {
		return nil, err
	}
	v, err := database.NewPersonalVault(ctx, h.db, owner, environment, host, keys)
	if err != nil {
		return nil, err
	}
	oidc := auth.NewPersonalOIDC()
	life, cancel := context.WithCancel(ctx)
	sessions, err := auth.NewPersonalSessions(life, v, h.cache, oidc, enabled)
	if err != nil {
		cancel()
		return nil, err
	}
	m := &personalManager{vault: v, sessions: sessions, cache: h.cache, addr: addr, enabled: enabled, verify: oidc.VerifyGrant,
		audit: func(action, id, result string) {
			log.Printf("personal_oauth action=%s id=%s result=%s", action, id, result)
		}}
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		cancel()
		return nil, personalipc.ErrChannel
	}
	return m.serve(life, cancel, tls.NewListener(ln, config)), nil
}

func (m *personalManager) serve(life context.Context, cancel context.CancelFunc, ln net.Listener) <-chan struct{} {
	server := &http.Server{Handler: m, BaseContext: func(net.Listener) context.Context { return life },
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 12 * time.Second, WriteTimeout: 170 * time.Second,
		IdleTimeout: 10 * time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
	done, serving, renewals := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(serving)
		defer cancel() // Losing the private entry point must also stop renewal.
		if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Print("personal_oauth private listener stopped")
		}
	}()
	go func() {
		defer close(renewals)
		if m.enabled {
			m.sessions.RunPersonalRenewals()
		}
	}()
	go func() {
		defer close(done)
		<-life.Done()
		// Sign-out deliberately outlives the owner's request after locally
		// fencing the session. Give its bounded cleanup time to finish.
		drain, stop := context.WithTimeout(context.Background(), 170*time.Second)
		defer stop()
		if server.Shutdown(drain) != nil {
			log.Print("personal_oauth private listener drain timed out")
			_ = server.Close()
		}
		<-serving
		<-renewals
	}()
	return done
}

func (m *personalManager) authorize(r *http.Request) bool {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || peer != "127.0.0.1" || r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || r.Host != m.addr ||
		r.Method != http.MethodPost || r.RequestURI != personalipc.Path || r.URL.RequestURI() != personalipc.Path ||
		len(r.Header.Values("Origin")) != 1 || r.Header.Get("Origin") != "https://"+m.addr ||
		len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Type") != "application/json" ||
		len(r.Header.Values("X-Personal-CSRF")) != 1 || len(r.Header.Values("Content-Encoding")) != 0 {
		return false
	}
	// A browser cannot create a cross-origin POST with this header. A short
	// single-use nonce also fences duplicated management requests across nodes.
	token, err := uuid.Parse(r.Header.Get("X-Personal-CSRF"))
	if err != nil || token.Version() != 7 || token.Variant() != uuid.RFC4122 || token.String() != r.Header.Get("X-Personal-CSRF") {
		return false
	}
	seconds, nanos := token.Time().UnixTime()
	delta := time.Since(time.Unix(seconds, nanos))
	if delta < -time.Minute || delta > time.Minute {
		return false
	}
	ok, err := m.cache.AcquireLease(r.Context(), "personal-owner-csrf", token.String(), "used", 125*time.Second)
	return err == nil && ok
}

func (m *personalManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "application/json")
	if !m.authorize(r) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	var in personalipc.Request
	if personalipc.Decode(r.Body, &in) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	action, id := "invalid", "-"
	if slices.Contains([]string{"list", "begin", "commit", "status", "cancel", "select", "disable", "signout", "rewrap"}, in.Action) {
		action = in.Action
	}
	reply, err := m.execute(r.Context(), in)
	if err != nil {
		m.audit(action, id, "denied")
		w.WriteHeader(http.StatusConflict)
		return
	}
	if personalipc.ValidID(in.RegistrationID) {
		id = in.RegistrationID
	}
	if reply.Receipt != nil {
		id = reply.Receipt.ID
	}
	if reply.Ticket != nil {
		id = reply.Ticket.ID
	}
	m.audit(action, id, "ok")
	_ = json.NewEncoder(w).Encode(reply)
}

func personalAccount(s database.PersonalSession) personalipc.Account {
	a := personalipc.Account{ID: s.RegistrationID, Label: s.Label, State: s.State, Version: s.Version, Generation: s.Generation,
		SelectionVersion: s.SelectionVersion, Selected: s.Selected, Refreshing: s.Refreshing, ExpiresAt: s.ExpiresAt}
	for _, name := range []string{"chatgpt.tokens.use.direct", "resource.invoke"} {
		if slices.Contains(strings.Fields(s.Scope), name) {
			a.Scopes = append(a.Scopes, name)
		}
	}
	if s.State == database.PersonalRestricted {
		switch fields := strings.Fields(s.Scope); {
		case !slices.Contains(fields, "chatgpt.tokens.use.direct"):
			a.Reason = "已登录，未授权使用订阅"
		case !slices.Contains(fields, "resource.invoke"):
			a.Reason = "缺少调用权限"
		case !s.ExpiresAt.After(time.Now()):
			a.Reason = "访问凭据有效期缺失或已过期"
		default:
			a.Reason = "需要重新授权以获取可续期凭据"
		}
	}
	if s.State == database.PersonalUnknown {
		a.Reason = "换发结果未知，已暂停，请核实后重新授权"
	}
	return a
}

func (m *personalManager) execute(ctx context.Context, in personalipc.Request) (personalipc.Reply, error) {
	var out personalipc.Reply
	v := m.vault
	if !m.enabled && !slices.Contains([]string{"list", "status", "cancel", "disable", "signout", "rewrap"}, in.Action) {
		return out, database.ErrPersonalInactive
	}
	if !in.Valid() || ctx.Err() != nil {
		return out, database.ErrPersonalTicket
	}
	switch in.Action {
	case "list":
		rows, err := v.List(ctx)
		if err != nil {
			return out, err
		}
		for _, s := range rows {
			out.Accounts = append(out.Accounts, personalAccount(s))
		}
	case "begin":
		ticket, err := v.BeginTransfer(ctx, in.RegistrationID, in.Version)
		if err != nil {
			return out, err
		}
		if ticket.RegistrationID != "" {
			s, err := v.Session(ctx, ticket.RegistrationID)
			if err != nil || s.Version != ticket.Version || s.Refreshing {
				return out, database.ErrPersonalConflict
			}
			out.ClientID, out.Subject = s.ClientID, s.Subject
		}
		out.Ticket = &ticket
	case "commit":
		t := *in.Ticket
		if t.Owner != v.Owner() || t.HostID != v.HostID() {
			return out, database.ErrPersonalTicket
		}
		receipt, err := v.VerifyTransfer(ctx, t)
		if err != nil {
			return out, err
		}
		if receipt.Status == "committed" {
			// Replays only read a receipt, never revalidate a consumed credential.
			out.Receipt = &receipt
			return out, nil
		}
		if receipt.Status != "pending" || !time.Now().Before(t.ExpiresAt) {
			return out, database.ErrPersonalTicket
		}
		if m.verify(ctx, auth.PersonalGrant{PersonalGrant: *in.Grant, Nonce: personalipc.Nonce(t)}) != nil {
			return out, auth.ErrPersonalIdentity
		}
		receipt, err = v.CommitTransfer(ctx, t, in.Label, *in.Grant)
		if err != nil || receipt.Status != "committed" {
			return out, database.ErrPersonalTicket
		}
		out.Receipt = &receipt
	case "status", "cancel":
		var receipt database.PersonalReceipt
		var err error
		if in.Action == "cancel" {
			receipt, err = v.CancelTransfer(ctx, in.TransferID)
		} else {
			receipt, err = v.TransferStatus(ctx, in.TransferID)
		}
		if err != nil {
			return out, err
		}
		out.Receipt = &receipt
	case "select":
		return out, v.SelectRegistration(ctx, in.RegistrationID, in.Version, in.SelectionVersion)
	case "disable":
		return out, v.DisableRegistration(ctx, in.RegistrationID, in.Version)
	case "rewrap":
		return out, v.Rewrap(ctx, in.RegistrationID, in.Version)
	case "signout":
		confirmed, err := m.sessions.SignOutRegistration(ctx, in.RegistrationID, in.Version)
		if err != nil {
			return out, err
		}
		if !confirmed {
			out.Notice = "本地已退出，远端撤销未确认。请在 ChatGPT 设置中断开应用。"
		} else {
			out.Notice = "已确认撤销并清除本地会话。"
		}
	default:
		return out, database.ErrPersonalInactive
	}
	return out, nil
}
