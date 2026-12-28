package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/internal/personalipc"
	"github.com/codex2api/internal/personaltest"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestPersonalOAuthTransferRecovery(t *testing.T) {
	for _, result := range []string{"committed", "ack_lost", "unknown", "failed_before", "wrong_host", "expired", "declined", "new_nonce",
		"foreign_client", "foreign_subject", "untrusted_id", "invalid_secret", "wrong_version", "wrong_receipt", "invalid_registration",
		"reused_ticket", "other_owner"} {
		t.Run(result, func(t *testing.T) {
			dir := t.TempDir()
			retry := result == "new_nonce" || result == "reused_ticket" || result == "other_owner"
			o := options{action: "login", label: "A", remote: "test-vm", targetHost: uuid.New().URN(), hostFile: filepath.Join(dir, "id"), retryInvalidGrant: retry}
			host, err := auth.LoadOrCreateHostID(o.hostFile)
			if err != nil {
				t.Fatal(err)
			}
			var ticket database.PersonalTicket
			registration := uuid.NewString()
			var statuses, commits, logins int
			var nonce string
			grant := database.PersonalGrant{AccessToken: uuid.NewString(), RefreshToken: uuid.NewString(), IDToken: uuid.NewString(), ClientID: "issued_app"}
			var output bytes.Buffer
			call := func(_ context.Context, in personalipc.Request) (personalipc.Reply, error) {
				switch in.Action {
				case "begin":
					if result == "reused_ticket" && logins == 1 {
						return personalipc.Reply{Ticket: &ticket}, nil
					}
					b := make([]byte, 32)
					rand.Read(b)
					ticket = database.PersonalTicket{Owner: "self", ID: uuid.NewString(), Secret: base64.RawURLEncoding.EncodeToString(b), ExpiresAt: time.Now().Add(5 * time.Minute), HostID: o.targetHost}
					switch result {
					case "other_owner":
						if logins == 1 {
							ticket.Owner = "other"
						}
					case "foreign_client":
						return personalipc.Reply{Ticket: &ticket, ClientID: "other"}, nil
					case "foreign_subject":
						return personalipc.Reply{Ticket: &ticket, Subject: "other"}, nil
					case "untrusted_id":
						ticket.ID = grant.RefreshToken + "\n"
					case "invalid_secret":
						ticket.Secret = "weak"
					}
					if result == "wrong_host" {
						ticket.HostID = host
					}
					if result == "expired" {
						ticket.ExpiresAt = time.Now().Add(-time.Minute)
					}
					return personalipc.Reply{Ticket: &ticket}, nil
				case "commit":
					commits++
					if *in.Ticket != ticket || *in.Grant != grant || commits != 1 {
						t.Fatal("wrong grant or double import")
					}
					if result == "ack_lost" || result == "unknown" || result == "failed_before" {
						return personalipc.Reply{}, io.ErrUnexpectedEOF
					}
				case "status":
					statuses++
					if statuses != 1 || in.Ticket != nil || in.Grant != nil || in.TransferID != ticket.ID {
						t.Fatal("recovery must be receipt only")
					}
					if result == "unknown" {
						return personalipc.Reply{}, io.ErrUnexpectedEOF
					}
					if result == "failed_before" {
						return personalipc.Reply{Receipt: &database.PersonalReceipt{ID: ticket.ID, Status: "pending"}}, nil
					}
				case "cancel":
					return personalipc.Reply{Receipt: &database.PersonalReceipt{ID: ticket.ID, Status: "cancelled"}}, nil
				default:
					t.Fatal("unexpected operation")
				}
				r := &database.PersonalReceipt{ID: ticket.ID, Status: "committed", RegistrationID: registration, Version: 1}
				switch result {
				case "wrong_receipt":
					r.ID = uuid.NewString()
				case "invalid_registration":
					r.RegistrationID = grant.RefreshToken + "\n"
				case "wrong_version":
					r.Version = 3
				}
				return personalipc.Reply{Receipt: r}, nil
			}
			login := func(_ context.Context, target auth.PersonalAuthorizationTarget, _ func(string) error) (auth.PersonalGrant, error) {
				logins++
				if target.HostID != host || target.Nonce != personalipc.Nonce(ticket) || nonce == target.Nonce {
					t.Fatal("target binding")
				}
				nonce = target.Nonce
				if retry && logins == 1 {
					return auth.PersonalGrant{PersonalGrant: database.PersonalGrant{ClientID: grant.ClientID}}, auth.ErrPersonalInvalidGrant
				}
				if logins > 1 && target.ClientID != grant.ClientID {
					t.Fatal("lost issued id")
				}
				if result == "declined" {
					return auth.PersonalGrant{}, auth.ErrPersonalDenied
				}
				return auth.PersonalGrant{PersonalGrant: grant, Nonce: nonce}, nil
			}
			err = authorize(t.Context(), o, call, login, nil, &output)
			switch result {
			case "reused_ticket", "other_owner":
				if !errors.Is(err, errLogin) || commits != 0 || logins != 1 {
					t.Fatal("retry lost owner binding or reused ticket")
				}
			case "unknown", "failed_before", "wrong_receipt", "invalid_registration":
				if !errors.Is(err, errPending) || commits != 1 || statuses != 1 {
					t.Fatal(err)
				}
			case "declined":
				if err == nil || commits > 0 {
					t.Fatal("denied")
				}
			case "wrong_version":
				if !errors.Is(err, errPending) || commits != 1 {
					t.Fatal("unexpected registration version")
				}
			case "expired", "wrong_host", "foreign_client", "foreign_subject", "untrusted_id", "invalid_secret":
				if err == nil || commits+logins != 0 {
					t.Fatal("invalid binding")
				}
			default:
				if err != nil || commits != 1 || (result == "new_nonce" && logins != 2) {
					t.Fatal(err)
				}
			}
			saved, _ := auth.LoadOrCreateHostID(o.hostFile)
			files, _ := os.ReadDir(dir)
			if saved != host || len(files) != 1 {
				t.Fatal("source retained a grant or changed host")
			}
			for _, secret := range []string{grant.AccessToken, grant.RefreshToken, grant.IDToken, grant.ClientID, ticket.Secret} {
				if strings.Contains(output.String(), secret) {
					t.Fatal("secret in CLI")
				}
			}
		})
	}
}

func testSSHKey(t *testing.T) (ssh.Signer, []byte) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return s, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func TestPersonalOAuthRestrictedSSH(t *testing.T) {
	host, _ := testSSHKey(t)
	owner, key := testSSHKey(t)
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(c ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if c.User() == "self" && bytes.Equal(k.Marshal(), owner.PublicKey().Marshal()) {
			return nil, nil
		}
		return nil, errInput
	}}
	cfg.AddHostKey(host)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	dir := t.TempDir()
	o := options{action: "login", remote: "self@" + ln.Addr().String(), identity: filepath.Join(dir, "key"), knownHosts: filepath.Join(dir, "hosts"), targetHost: uuid.New().URN()}
	if os.WriteFile(o.identity, key, 0600) != nil || personaltest.Restrict(o.identity) != nil {
		t.Fatal("key permissions")
	}
	var calls atomic.Int32
	call := func(_ context.Context, in personalipc.Request) (personalipc.Reply, error) {
		if in.Action != "commit" || in.Grant == nil || in.Grant.RefreshToken != "synthetic-rotating-value" {
			return personalipc.Reply{}, errInput
		}
		calls.Add(1)
		return personalipc.Reply{Receipt: &database.PersonalReceipt{Status: "committed"}}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	for _, pin := range []ssh.PublicKey{owner.PublicKey(), host.PublicKey()} {
		if err := os.WriteFile(o.knownHosts, []byte(knownhosts.Line([]string{ln.Addr().String()}, pin)+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := personaltest.Restrict(o.knownHosts); err != nil {
			t.Fatal(err)
		}
		client, err := sshImport(o)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
			sc, sessions, requests, err := ssh.NewServerConn(conn, cfg)
			if err != nil {
				return
			}
			defer sc.Close()
			go ssh.DiscardRequests(requests)
			incoming, ok := <-sessions
			if !ok || incoming.ChannelType() != "session" {
				return
			}
			stream, reqs, err := incoming.Accept()
			if err != nil {
				return
			}
			defer stream.Close()
			req, ok := <-reqs
			var command struct{ Command string }
			if !ok || req.Type != "exec" || ssh.Unmarshal(req.Payload, &command) != nil || command.Command != importCommand {
				return
			}
			_ = req.Reply(true, nil)
			if receive(ctx, command.Command, stream, stream, call) != nil {
				return
			}
			_, _ = stream.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{0}))
		}()
		out, err := client(ctx, personalipc.Request{Action: "commit", Ticket: &database.PersonalTicket{ID: uuid.NewString()}, Grant: &database.PersonalGrant{RefreshToken: "synthetic-rotating-value"}})
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("SSH timeout")
		}
		if bytes.Equal(pin.Marshal(), host.PublicKey().Marshal()) {
			if err != nil || out.Receipt == nil || out.Receipt.Status != "committed" || calls.Load() != 1 {
				t.Fatal("ssh commit", err)
			}
		} else if err == nil || calls.Load() != 0 {
			t.Fatal("bad host key")
		}
	}
	for _, msg := range []string{`{"Action":"select"}`, `{"Action":"commit","action":"status"}`, `{"Action":"list"}`, `{"Action":"begin"}{}`, `{"Action":"status","Other":"x"}`} {
		if receive(ctx, importCommand, strings.NewReader(msg), io.Discard, call) == nil {
			t.Fatal("unexpected command")
		}
	}
	if receive(ctx, importCommand+" other", strings.NewReader(`{}`), io.Discard, call) == nil {
		t.Fatal("unrestricted command")
	}
}

func TestPersonalOAuthVerifiedSSHHostPins(t *testing.T) {
	host, _ := testSSHKey(t)
	other, _ := testSSHKey(t)
	for _, addr := range []string{"vm.invalid:22", "127.0.0.1:22022", "[::1]:2222"} {
		name := knownhosts.Normalize(addr)
		key := string(ssh.MarshalAuthorizedKey(host.PublicKey()))
		for _, pin := range []string{name, "another.invalid," + name, knownhosts.HashHostname(name)} {
			data := []byte("# operator pin\n" + pin + " " + key)
			check, err := sshPins(data, addr)
			clear(data)
			if err != nil || check(addr, nil, host.PublicKey()) != nil ||
				check(addr, nil, other.PublicKey()) == nil || check("another.invalid:22", nil, host.PublicKey()) == nil {
				t.Fatal("SSH host or key binding lost")
			}
		}
		for _, line := range []string{"unknown.invalid " + key, "* " + key, name + ",!other " + key,
			"@cert-authority " + name + " " + key, name + " " + key + "@revoked " + name + " " + key,
			knownhosts.HashHostname("unknown.invalid") + " " + key, name + " bad key"} {
			if _, err := sshPins([]byte(line), addr); !errors.Is(err, personalipc.ErrChannel) {
				t.Fatal("untrusted SSH file accepted")
			}
		}
	}
}

func TestPersonalOAuthRejectsConfusedTransferOperations(t *testing.T) {
	called := 0
	call := func(context.Context, personalipc.Request) (personalipc.Reply, error) {
		called++
		return personalipc.Reply{}, nil
	}
	for _, msg := range []string{
		`{"Action":"begin","Grant":{}}`, `{"Action":"begin","Version":1}`,
		`{"Action":"status","TransferID":"invalid"}`, `{"Action":"cancel","Ticket":{}}`,
		`{"Action":"commit","Grant":{}}`, `{"Action":"select"}`, `null`,
	} {
		if receive(t.Context(), importCommand, strings.NewReader(msg), io.Discard, call) == nil || called != 0 {
			t.Fatal("ambiguous transfer reached owner API")
		}
	}
	id := uuid.NewString()
	r := &database.PersonalReceipt{ID: id, Status: "pending"}
	if !validReceipt(personalipc.Reply{Receipt: r}, id) {
		t.Fatal("correct pending acknowledgement rejected")
	}
	for _, out := range []personalipc.Reply{
		{Receipt: r, Notice: "untrusted"}, {Receipt: r, Accounts: []personalipc.Account{{}}},
		{Receipt: r, Ticket: &database.PersonalTicket{}}, {Receipt: &database.PersonalReceipt{ID: id, Status: "bad"}},
		{Receipt: &database.PersonalReceipt{ID: id, Status: "cancelled", RegistrationID: uuid.NewString()}},
	} {
		if validReceipt(out, id) {
			t.Fatal("ambiguous receipt accepted")
		}
	}
}

func TestPersonalOAuthCLIClosed(t *testing.T) {
	t.Setenv("PERSONAL_OAUTH_ENABLED", "")
	t.Setenv("PERSONAL_OAUTH_CLEANUP_ONLY", "")
	path := filepath.Join(t.TempDir(), "host")
	if run(t.Context(), options{action: "login", hostFile: path}, io.Discard) == nil {
		t.Fatal("disabled")
	}
	if err := run(t.Context(), options{action: "receive"}, io.Discard); !errors.Is(err, personalipc.ErrChannel) {
		t.Fatal("disabled receiver reached stdin")
	}
	t.Setenv("PERSONAL_OAUTH_ENABLED", "true")
	t.Setenv("PERSONAL_OAUTH_CLEANUP_ONLY", "true")
	if err := run(t.Context(), options{action: "login", hostFile: path}, io.Discard); !errors.Is(err, personalipc.ErrChannel) {
		t.Fatal("incompatible modes accepted")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("disabled wrote host")
	}
	for _, v := range [][]string{{"login", "-id", "bad"}, {"select", "-version", "1", "-id", "id"}, {"signout", "-id", "id"}, {"list", "-remote", "vm"}, {"login", "-token", "x"}} {
		if _, err := parse(v); err == nil {
			t.Fatal("unsafe arguments")
		}
	}
}
