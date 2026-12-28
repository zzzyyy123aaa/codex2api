package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/codex2api/internal/personalipc"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const importCommand = "personal_oauth receive"

// Install as an authorized_keys forced command, with forwarding, PTY and user
// rc disabled. Neither arbitrary commands nor credentials appear in SSH argv.
func receive(ctx context.Context, original string, r io.Reader, w io.Writer, call ownerCall) error {
	if original != importCommand {
		return errInput
	}
	var in personalipc.Request
	if personalipc.Decode(r, &in) != nil || !in.ValidTransfer() {
		return errInput
	}
	out, err := call(ctx, in)
	if err != nil {
		return personalipc.ErrChannel
	}
	if json.NewEncoder(w).Encode(out) != nil {
		return personalipc.ErrChannel
	}
	return nil
}

// OpenSSH's optional |1| host-name mask uses HMAC-SHA1. It is only a
// lookup format. Authentication below compares the complete public key.
func matchesSSHName(name, expected string) bool {
	if !strings.HasPrefix(name, "|1|") {
		return name == expected
	}
	saltText, hashText, ok := strings.Cut(name[3:], "|")
	salt, err := base64.StdEncoding.DecodeString(saltText)
	if !ok || err != nil || len(salt) != sha1.Size {
		return false
	}
	hash, err := base64.StdEncoding.DecodeString(hashText)
	if err != nil {
		return false
	}
	mac := hmac.New(sha1.New, salt)
	_, _ = mac.Write([]byte(expected))
	return hmac.Equal(hash, mac.Sum(nil))
}

// Parse the exact bytes read through the permission-checked handle.
// knownhosts.New would reopen the path. A dedicated pin file must not
// grant wildcard or CA authority, or silently ignore revocation markers.
func sshPins(data []byte, addr string) (ssh.HostKeyCallback, error) {
	expected := knownhosts.Normalize(addr)
	pins := make(map[string]bool)
	for line := range bytes.Lines(data) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		marker, names, pub, _, _, err := ssh.ParseKnownHosts(line)
		_, cert := pub.(*ssh.Certificate)
		if err != nil || marker != "" || cert || line[0] == '@' {
			return nil, personalipc.ErrChannel
		}
		for _, name := range names {
			if name == "" || strings.ContainsAny(name, "*?!") {
				return nil, personalipc.ErrChannel
			}
			if matchesSSHName(name, expected) {
				pins[string(pub.Marshal())] = true
			}
		}
	}
	if len(pins) == 0 {
		return nil, personalipc.ErrChannel
	}
	return func(address string, _ net.Addr, key ssh.PublicKey) error {
		if address != addr || !pins[string(key.Marshal())] {
			return personalipc.ErrChannel
		}
		return nil
	}, nil
}

func sshImport(o options) (ownerCall, error) {
	user, addr, found := strings.Cut(o.remote, "@")
	host, port, err := net.SplitHostPort(addr)
	n, e := strconv.Atoi(port)
	if !found || err != nil || user == "" || host == "" || n <= 0 || n > 65535 || e != nil ||
		strconv.Itoa(n) != port || net.JoinHostPort(host, port) != addr || strings.ContainsAny(host, "@*?!,|") ||
		strings.ContainsAny(o.remote, "\x00\r\n\t ") || o.identity == "" || o.knownHosts == "" ||
		((o.action == "login" || o.action == "reauth" || o.targetHost != "") && !validHost(o.targetHost)) {
		return nil, errInput
	}
	// Use a dedicated, operator-controlled known_hosts, never a new pin
	// learned from the connection itself. Check permissions before parsing.
	data, err := personalipc.ReadSecret(o.knownHosts)
	if err != nil {
		return nil, err
	}
	pin, err := sshPins(data, addr)
	if err != nil {
		return nil, personalipc.ErrChannel
	}
	key, err := personalipc.ReadSecret(o.identity)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		return nil, personalipc.ErrChannel
	}
	alg := ssh.SupportedAlgorithms()
	config := &ssh.ClientConfig{User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: pin,
		Config: ssh.Config{KeyExchanges: alg.KeyExchanges, Ciphers: alg.Ciphers, MACs: alg.MACs}, HostKeyAlgorithms: alg.HostKeys}
	return func(ctx context.Context, in personalipc.Request) (personalipc.Reply, error) {
		var out personalipc.Reply
		if !in.ValidTransfer() {
			return out, personalipc.ErrChannel
		}
		dial := net.Dialer{Timeout: 8 * time.Second}
		conn, err := dial.DialContext(ctx, "tcp", addr)
		if err != nil {
			return out, personalipc.ErrChannel
		}
		defer conn.Close()
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stop()
		_ = conn.SetDeadline(time.Now().Add(40 * time.Second))
		cc, ch, requests, err := ssh.NewClientConn(conn, addr, config)
		if err != nil {
			return out, personalipc.ErrChannel
		}
		client := ssh.NewClient(cc, ch, requests)
		defer client.Close()
		session, err := client.NewSession()
		if err != nil {
			return out, personalipc.ErrChannel
		}
		defer session.Close()
		data, err := json.Marshal(in)
		if err != nil || len(data) > personalipc.Limit {
			return out, personalipc.ErrChannel
		}
		defer clear(data)
		// Write synchronously. Session.Stdin would let a background copier
		// race the deferred clear on a failed or truncated response.
		stdin, err := session.StdinPipe()
		if err != nil {
			return out, personalipc.ErrChannel
		}
		session.Stderr = io.Discard
		stdout, err := session.StdoutPipe()
		if err != nil || session.Start(importCommand) != nil {
			return out, personalipc.ErrChannel
		}
		n, err := stdin.Write(data)
		if err != nil || n != len(data) || stdin.Close() != nil || personalipc.Decode(stdout, &out) != nil || session.Wait() != nil {
			return personalipc.Reply{}, personalipc.ErrChannel
		}
		return out, nil
	}, nil
}
