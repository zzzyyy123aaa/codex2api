// personal_oauth is a private client for a single, owner-controlled runtime.
// No credential, authorization URL or provider response is printed by this tool.
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"
	"unicode"

	"github.com/codex2api/auth"
	"github.com/codex2api/internal/personalipc"
	"github.com/google/uuid"
)

type ownerCall func(context.Context, personalipc.Request) (personalipc.Reply, error)
type loginFunc func(context.Context, auth.PersonalAuthorizationTarget, func(string) error) (auth.PersonalGrant, error)

var errInput = errors.New("请使用明确的操作、目标注册和版本")
var errPending = errors.New("移交结果未确认。请按移交 ID 查询状态，未确认前禁止重复授权或换发")
var errLogin = errors.New("授权未完成，请检查授权范围、身份和来源主机")
var errRejected = errors.New("移交已失效，目标未接收此会话")

type options struct {
	retryInvalidGrant                                                               bool
	retry                                                                           *retryBinding
	action, id, label, transfer, hostFile, remote, identity, knownHosts, targetHost string
	consent                                                                         bool
	version, selection                                                              int64
}

type retryBinding struct {
	transfer, client, subject, owner, sourceHost string
}

func parse(args []string) (options, error) {
	o := options{selection: -1}
	if len(args) == 0 {
		return o, errInput
	}
	o.action = args[0]
	fs := flag.NewFlagSet("personal_oauth", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.id, "id", "", "registration ID")
	fs.StringVar(&o.label, "label", "", "nonsecret local label")
	fs.StringVar(&o.transfer, "transfer", "", "transfer ID")
	fs.StringVar(&o.hostFile, "host-file", os.Getenv("PERSONAL_OAUTH_HOST_FILE"), "local host identifier path")
	fs.StringVar(&o.remote, "remote", "", "SSH user@host:port")
	fs.StringVar(&o.identity, "identity", "", "SSH key path")
	fs.StringVar(&o.knownHosts, "known-hosts", "", "known_hosts path")
	fs.StringVar(&o.targetHost, "target-host", "", "expected VM host identifier")
	fs.BoolVar(&o.consent, "consent", false, "request fresh consent on reauthorization")
	fs.BoolVar(&o.retryInvalidGrant, "retry-invalid-grant", false, "allow a second browser consent with a fresh transfer")
	fs.Int64Var(&o.version, "version", 0, "registration version")
	fs.Int64Var(&o.selection, "selection", -1, "current selection version")
	if fs.Parse(args[1:]) != nil || fs.NArg() != 0 {
		return o, errInput
	}
	if o.remote == "" && (o.identity != "" || o.knownHosts != "" || o.targetHost != "") {
		return o, errInput
	}
	if (o.consent && o.action != "reauth") || (o.retryInvalidGrant && o.action != "login" && o.action != "reauth") {
		return o, errInput
	}
	if (o.action != "login" && o.label != "") || (o.action != "select" && o.selection != -1) ||
		(o.action != "status" && o.action != "cancel" && o.transfer != "") {
		return o, errInput
	}
	switch o.action {
	case "login":
		if o.hostFile == "" || o.id != "" || o.version != 0 || o.label == "" || strings.TrimSpace(o.label) != o.label ||
			len(o.label) > 128 || strings.IndexFunc(o.label, unicode.IsControl) != -1 {
			return o, errInput
		}
	case "reauth", "select", "disable", "signout", "rewrap":
		if !personalipc.ValidID(o.id) || o.version < 1 || (o.action == "select" && o.selection < 0) || (o.action == "reauth" && o.hostFile == "") {
			return o, errInput
		}
	case "status", "cancel":
		if !personalipc.ValidID(o.transfer) || o.id != "" || o.version != 0 {
			return o, errInput
		}
	case "list", "receive", "dashboard":
		if len(args) != 1 {
			return o, errInput
		}
	default:
		return o, errInput
	}
	if o.remote != "" && (o.action != "login" && o.action != "reauth" && o.action != "status" && o.action != "cancel") {
		return o, errInput
	}
	return o, nil
}

func validHost(s string) bool {
	id, err := uuid.Parse(s)
	return err == nil && id.Version() == 4 && id.Variant() == uuid.RFC4122 && s == id.URN()
}

// A status query never returns a fresh capability or an account projection.
// Validate the entire reply before trusting it as an ACK or printing any text.
func validReceipt(out personalipc.Reply, id string) bool {
	r := out.Receipt
	if !personalipc.ValidID(id) || r == nil || r.ID != id || out.Ticket != nil || len(out.Accounts) != 0 ||
		out.ClientID != "" || out.Subject != "" || out.Notice != "" {
		return false
	}
	switch r.Status {
	case "committed":
		return personalipc.ValidID(r.RegistrationID) && r.Version > 0
	case "pending", "expired", "cancelled":
		return r.RegistrationID == "" && r.Version == 0
	}
	return false
}

func authorize(ctx context.Context, o options, call ownerCall, login loginFunc, open func(string) error, w io.Writer) error {
	host, err := auth.LoadOrCreateHostID(o.hostFile)
	if err != nil {
		return errInput
	}
	offer, err := call(ctx, personalipc.Request{Action: "begin", RegistrationID: o.id, Version: o.version})
	if err != nil || offer.Ticket == nil {
		return personalipc.ErrChannel
	}
	t := *offer.Ticket
	secret, decodeErr := base64.RawURLEncoding.Strict().DecodeString(t.Secret)
	defer clear(secret)
	if !personalipc.ValidID(t.ID) || decodeErr != nil || len(secret) != 32 || len(t.Secret) != 43 ||
		t.RegistrationID != o.id || t.Version != o.version || strings.TrimSpace(t.Owner) == "" || !validHost(t.HostID) ||
		offer.Receipt != nil || offer.Notice != "" || len(offer.Accounts) != 0 ||
		(o.id == "" && (offer.ClientID != "" || offer.Subject != "")) ||
		(o.id != "" && (offer.ClientID == "" || strings.TrimSpace(offer.Subject) == "")) ||
		(o.remote == "" && t.HostID != host) || (o.remote != "" && (t.HostID == host || o.targetHost != t.HostID)) ||
		!t.ExpiresAt.After(time.Now()) || t.ExpiresAt.After(time.Now().Add(6*time.Minute)) {
		return errInput
	}
	if previous := o.retry; previous != nil {
		if previous.transfer == t.ID || previous.owner != t.Owner || previous.sourceHost != host ||
			previous.subject != offer.Subject || (o.id != "" && offer.ClientID != previous.client) {
			return errLogin
		}
		offer.ClientID = previous.client
	}
	if _, err := fmt.Fprintf(w, "移交 ID %s\n", t.ID); err != nil {
		_, _ = call(ctx, personalipc.Request{Action: "cancel", TransferID: t.ID})
		return errInput
	}
	attempt, cancel := context.WithDeadline(ctx, t.ExpiresAt)
	defer cancel()
	target := auth.PersonalAuthorizationTarget{HostID: host, Owner: t.Owner, RegistrationID: o.id, Version: o.version,
		Subject: offer.Subject, ClientID: offer.ClientID, Nonce: personalipc.Nonce(t), RequestConsent: o.consent}
	g, err := login(attempt, target, open)
	if o.retryInvalidGrant && errors.Is(err, auth.ErrPersonalInvalidGrant) && g.ClientID != "" && ctx.Err() == nil {
		// A failed exchange never replays the authorization code. One fresh
		// browser flow may reuse only the issued ID, never the old verifier.
		cancel()
		res, e := call(ctx, personalipc.Request{Action: "cancel", TransferID: t.ID})
		if e != nil || !validReceipt(res, t.ID) || res.Receipt.Status != "cancelled" {
			return errPending
		}
		o.retryInvalidGrant = false
		o.retry = &retryBinding{transfer: t.ID, client: g.ClientID, subject: target.Subject, owner: t.Owner, sourceHost: host}
		return authorize(ctx, o, call, login, open, w)
	}
	if err != nil || g.Nonce != target.Nonce || attempt.Err() != nil ||
		(target.ClientID != "" && target.ClientID != g.ClientID) || (target.Subject != "" && target.Subject != g.Subject) {
		_, _ = call(ctx, personalipc.Request{Action: "cancel", TransferID: t.ID})
		return errLogin
	}
	// The source is not a credential store. Its sole in-memory grant is now
	// frozen. From here on only status queries are permitted, never refresh.
	reply, sendErr := call(ctx, personalipc.Request{Action: "commit", Ticket: &t, Label: o.label, Grant: &g.PersonalGrant})
	g = auth.PersonalGrant{}
	t.Secret = ""
	if sendErr != nil || !validReceipt(reply, t.ID) {
		reply, err = call(ctx, personalipc.Request{Action: "status", TransferID: t.ID})
		if err != nil {
			return errPending
		}
	}
	if !validReceipt(reply, t.ID) {
		return errPending
	}
	r := reply.Receipt
	switch r.Status {
	case "committed":
		if (o.id != "" && o.id != r.RegistrationID) || r.Version != o.version+1 {
			return errPending
		}
		fmt.Fprintf(w, "已保存注册 %s，版本 %d。请在目标主机查看 list 并显式选择。\n", r.RegistrationID, r.Version)
		return nil
	case "cancelled", "expired":
		return errRejected
	default:
		return errPending
	}
}

func run(ctx context.Context, o options, w io.Writer) error {
	enabled, cleanup := os.Getenv("PERSONAL_OAUTH_ENABLED") == "true", os.Getenv("PERSONAL_OAUTH_CLEANUP_ONLY") == "true"
	if enabled == cleanup || (cleanup && (o.action == "login" || o.action == "reauth" || o.action == "select")) {
		return personalipc.ErrChannel
	}
	if o.action == "dashboard" {
		if cleanup || o.hostFile == "" {
			return personalipc.ErrChannel
		}
		return servePersonalDashboard(ctx, o, w)
	}
	if o.action == "receive" {
		return receive(ctx, os.Getenv("SSH_ORIGINAL_COMMAND"), os.Stdin, w, func(ctx context.Context, in personalipc.Request) (personalipc.Reply, error) {
			if cleanup && in.Action != "status" && in.Action != "cancel" {
				return personalipc.Reply{}, personalipc.ErrChannel
			}
			return personalipc.Call(ctx, in)
		})
	}
	call := ownerCall(personalipc.Call)
	if o.remote != "" {
		var err error
		call, err = sshImport(o)
		if err != nil {
			return err
		}
	}
	if o.action == "login" || o.action == "reauth" {
		return authorize(ctx, o, call, auth.NewPersonalOIDC().BeginAuthorization, openBrowser, w)
	}
	in := personalipc.Request{Action: o.action, RegistrationID: o.id, Version: o.version, TransferID: o.transfer}
	if o.action == "select" {
		in.SelectionVersion = o.selection
	}
	out, err := call(ctx, in)
	if err != nil {
		return err
	}
	if (o.action == "status" || o.action == "cancel") && !validReceipt(out, o.transfer) {
		return errPending
	}
	for _, a := range out.Accounts {
		fmt.Fprintf(w, "%s %q state=%s version=%d selection=%d selected=%t refreshing=%t %s\n", a.ID, a.Label, a.State, a.Version, a.SelectionVersion, a.Selected, a.Refreshing, a.Reason)
	}
	if r := out.Receipt; r != nil {
		fmt.Fprintf(w, "移交 %s %s 注册 %s 版本 %d\n", r.ID, r.Status, r.RegistrationID, r.Version)
	}
	if out.Notice != "" {
		fmt.Fprintln(w, out.Notice)
	}
	return nil
}

func main() {
	args := os.Args[1:]
	if len(args) == 0 || args[0] == "--help" {
		fmt.Println("personal_oauth dashboard | login | reauth | list | select | disable | signout | status | cancel | rewrap\n请参阅 docs/PERSONAL_OAUTH.md，所有操作仅限实例所有者。")
		return
	}
	o, err := parse(args)
	if err == nil {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		err = run(ctx, o, os.Stdout)
		stop()
	}
	if err != nil {
		if o.action != "receive" {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}
}
