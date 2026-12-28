package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/cache"
	"github.com/codex2api/database"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

type personalSourceFunc func() database.PersonalSession

func (s personalSourceFunc) SelectedPersonalSession(context.Context) (database.PersonalSession, error) {
	return s(), nil
}

type personalMockFunc func(*http.Request) (*http.Response, error)

func (f personalMockFunc) simulatePersonal(r *http.Request) (*http.Response, error) { return f(r) }

const (
	personalDelta     = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"sample\"}\n\n"
	personalCompleted = "data: {\"type\":\"response.completed\"}\n\n"
	personalPath      = "/v1/responses"
	personalExample   = `{"model":"model-a","input":[{"role":"user","content":"sample"}],"store":false,"stream":true}`
)

func personalTestSession(id string, n int64) database.PersonalSession {
	return database.PersonalSession{
		Owner: "owner", HostID: "host", RegistrationID: id, State: database.PersonalActive, Selected: true, Version: 1, Generation: 1, SelectionVersion: n,
		PersonalGrant: database.PersonalGrant{Issuer: "https://auth.openai.com", ClientID: "issued-" + id, Subject: "sub-" + id, AccessToken: "mock-access-" + id, Scope: "openid resource.invoke chatgpt.tokens.use.direct", ExpiresAt: time.Unix(2000, 0)},
	}
}

func personalReply(status int, media, body string) *http.Response {
	h := http.Header{}
	h.Set("X-Request-ID", "req_simulated")
	h.Set("Content-Type", media)
	return &http.Response{Header: h, StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func personalDirectory(id string) *http.Response {
	return personalReply(200, "application/json", `{"models":[{"slug":"model-`+id+`","display_name":"First","visibility":"list"},{"slug":"hidden","display_name":"Hide","visibility":"hide"},{"slug":"common","display_name":"Second","visibility":"list"}]}`)
}

func personalHarness(s *database.PersonalSession, mock personalMockFunc) *personalResponses {
	return &personalResponses{enabled: true, source: personalSourceFunc(func() database.PersonalSession { return *s }), mock: mock, now: func() time.Time { return time.Unix(1000, 0) }}
}

func personalList(t *testing.T, p *personalResponses) *PersonalCatalog {
	t.Helper()
	c, err := p.ListPersonalModels(context.Background())
	if err != nil {
		t.Fatalf("list models: %v", err)
	}
	return c
}

func personalStream(p *personalResponses, c *PersonalCatalog, body string) error {
	return p.StreamPersonalResponse(context.Background(), c, http.MethodPost, personalPath, []byte(body), func([]byte) error { return nil })
}

func TestPersonalResponsesAlternatingRegistrations(t *testing.T) {
	var s database.PersonalSession
	var lists, posts int
	p := personalHarness(&s, func(req *http.Request) (*http.Response, error) {
		if len(req.Header.Values("Authorization")) != 1 || req.Header.Get("Authorization") != "Bearer "+s.AccessToken {
			t.Fatal("credential crossed account")
		}
		for name := range req.Header {
			if name != "Authorization" && name != "Accept" && name != "Content-Type" {
				t.Fatal("legacy, paid or extra header")
			}
		}
		switch req.Method {
		case http.MethodGet:
			if req.URL.String() != "https://api.openai.com/v1/models" || req.Header.Get("Accept") != "application/json" || req.Body != nil {
				t.Fatal("wrong discovery request")
			}
			lists++
			return personalDirectory(s.RegistrationID), nil
		case http.MethodPost:
			b, err := io.ReadAll(req.Body)
			if err != nil || req.GetBody != nil || gjson.GetBytes(b, "model").Str != "model-"+s.RegistrationID || req.URL.String() != "https://api.openai.com/v1/responses" || req.Header.Get("Content-Type") != "application/json" || req.Header.Get("Accept") != "text/event-stream" {
				t.Fatal("incorrect personal inference endpoint, body or headers")
			}
			posts++
			return personalReply(200, "text/event-stream; charset=utf-8", personalDelta+personalCompleted), nil
		default:
			t.Fatal("unknown method")
		}
		return nil, nil
	})
	var old *PersonalCatalog
	for i := range 100 {
		id := []string{"a", "b"}[i%2]
		s = personalTestSession(id, int64(i+1))
		if old != nil && !errors.Is(personalStream(p, old, strings.Replace(personalExample, "model-a", "common", 1)), ErrPersonalSelection) {
			t.Fatal("old continuation accepted")
		}
		c := personalList(t, p)
		models := c.Models()
		if !slices.Equal(models, []PersonalModel{{"model-" + id, "First"}, {"common", "Second"}}) {
			t.Fatal("visibility or order lost")
		}
		models[0].Slug = "hidden"
		if !errors.Is(personalStream(p, c, strings.Replace(personalExample, "model-a", "hidden", 1)), ErrPersonalCapability) {
			t.Fatal("catalog mutation exposed hidden model")
		}
		var events []string
		err := p.StreamPersonalResponse(context.Background(), c, http.MethodPost, personalPath, []byte(strings.Replace(personalExample, "model-a", "model-"+id, 1)), func(b []byte) error {
			events = append(events, gjson.GetBytes(b, "type").Str)
			return nil
		})
		if err != nil || !slices.Equal(events, []string{"response.output_text.delta", "response.completed"}) {
			t.Fatalf("round %d stream %v", i, err)
		}
		old = c
	}
	if lists != 100 || posts != 100 {
		t.Fatal("missing requests or replay")
	}
}

func TestPersonalResponsesOffAndSelectionFences(t *testing.T) {
	base := personalTestSession("a", 1)
	s := base
	calls := 0
	p := personalHarness(&s, func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != http.MethodGet {
			t.Fatal("unexpected inference")
		}
		return personalDirectory("a"), nil
	})
	p.enabled = false
	if _, err := p.ListPersonalModels(context.Background()); !errors.Is(err, ErrPersonalUnavailable) || calls != 0 {
		t.Fatal("disabled discovery")
	}
	p.enabled = true
	c := personalList(t, p)
	p.enabled = false
	if !errors.Is(personalStream(p, c, personalExample), ErrPersonalUnavailable) {
		t.Fatal("disabled inference")
	}
	p.enabled = true
	for _, change := range []func(*database.PersonalSession){
		func(s *database.PersonalSession) { s.Scope = "resource.invoke chatgpt.tokens.use.direct.extra" },
		func(s *database.PersonalSession) { s.Scope = "chatgpt.tokens.use.direct" },
		func(s *database.PersonalSession) { s.ExpiresAt = p.clock() },
		func(s *database.PersonalSession) { s.Issuer = "https://other.invalid" },
		func(s *database.PersonalSession) { s.State = database.PersonalRestricted },
		func(s *database.PersonalSession) { s.State = database.PersonalSignedOut },
		func(s *database.PersonalSession) { s.Refreshing = true },
		func(s *database.PersonalSession) { s.Uncertain = true },
		func(s *database.PersonalSession) { s.Selected = false },
		func(s *database.PersonalSession) { s.AccessToken += "\r\nX: invalid" },
	} {
		s = base
		change(&s)
		if _, err := p.ListPersonalModels(context.Background()); !errors.Is(err, ErrPersonalSelection) {
			t.Fatal("unauthorized discovery")
		}
		if !errors.Is(personalStream(p, c, personalExample), ErrPersonalSelection) {
			t.Fatal("unauthorized inference")
		}
	}
	for _, change := range []func(*database.PersonalSession){
		func(s *database.PersonalSession) { s.Generation++ },
		func(s *database.PersonalSession) { s.Version++ },
		func(s *database.PersonalSession) { s.SelectionVersion += 2 },
		func(s *database.PersonalSession) { s.Owner = "other" },
		func(s *database.PersonalSession) { s.HostID = "other" },
		func(s *database.PersonalSession) { s.RegistrationID = "other" },
		func(s *database.PersonalSession) { s.AccessToken = "rotated" },
	} {
		s = base
		change(&s)
		if !errors.Is(personalStream(p, c, personalExample), ErrPersonalSelection) {
			t.Fatal("stale catalog admitted")
		}
	}
	if calls != 1 {
		t.Fatal("extra simulation call")
	}
	s = base
	personalList(t, p)
	if !errors.Is(personalStream(p, c, personalExample), ErrPersonalSelection) {
		t.Fatal("superseded model list")
	}
	p.mock = personalMockFunc(func(r *http.Request) (*http.Response, error) {
		s = personalTestSession("b", 2)
		return personalDirectory("a"), nil
	})
	if _, err := p.ListPersonalModels(context.Background()); !errors.Is(err, ErrPersonalSelection) {
		t.Fatal("account changed during discovery")
	}
}

func TestPersonalResponsesCapabilities(t *testing.T) {
	s := personalTestSession("a", 1)
	p := personalHarness(&s, func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Fatal("unsupported request sent")
		}
		return personalDirectory("a"), nil
	})
	c := personalList(t, p)
	for _, route := range [][2]string{{"GET", personalPath}, {"WS", personalPath}, {"POST", "/v1/responses/compact"}, {"POST", "/v1/chat/completions"}, {"POST", "/backend-api/codex/responses"}, {"POST", "/v1/responses?account=b"}} {
		if !errors.Is(p.StreamPersonalResponse(context.Background(), c, route[0], route[1], []byte(personalExample), func([]byte) error { return nil }), ErrPersonalCapability) {
			t.Fatal("unsupported protocol admitted")
		}
	}
	add := func(field string) string { return strings.TrimSuffix(personalExample, "}") + "," + field + "}" }
	input := func(items string) string {
		return strings.Replace(personalExample, `{"role":"user","content":"sample"}`, items, 1)
	}
	for _, body := range []string{
		add(`"tools":[{"type":"namespace","name":"math","tools":[{"type":"function","name":"sum","parameters":{"type":"object"}}]}]`),
		input(`{"type":"additional_tools","role":"developer","tools":[{"type":"custom","name":"inspect"}]},{"role":"user","content":[{"type":"input_text","text":"sample"}]}`),
		input(`{"role":"user","content":"sample"},{"type":"function_call","name":"sum","namespace":"math","call_id":"one","arguments":"{}"},{"type":"function_call_output","call_id":"one","output":"ok"}`),
	} {
		if err := ValidatePersonalRequest("POST", personalPath, []byte(body), c); err != nil {
			t.Fatal("supported input rejected", err)
		}
	}
	bad := []string{
		strings.Replace(personalExample, `"store":false,`, "", 1),
		strings.Replace(personalExample, "false", "true", 1),
		strings.Replace(personalExample, "true", "false", 1),
		strings.Replace(personalExample, `[{"role":"user","content":"sample"}]`, `"sample"`, 1),
		strings.Replace(personalExample, "model-a", "model-b", 1),
		add(`"st\u006fre":true`),
		add(`"tools":[{"type":"function","name":"bare"}]`),
		input(`{"type":"message","role":"system","content":"sample"}`),
		input(`{"role":"user","content":[{"type":"input_audio","data":"sample"}]}`),
		input(`{"role":"user","content":"sample"},{"type":"function_call","call_id":"one","name":"sample","arguments":"{}"}`),
		input(`{"role":"user","content":"sample"},{"type":"custom_tool_call_output","call_id":"bad","output":"sample"}`),
		input(`{"role":"developer","content":"sample","role":"user"}`),
	}
	for _, f := range strings.Fields("previous_response_id background conversation max_output_tokens max_tool_calls metadata moderation multi_agent prompt prompt_cache_retention safety_identifier temperature top_logprobs top_p truncation user service_tier") {
		bad = append(bad, add(`"`+f+`":null`))
	}
	for _, tool := range strings.Fields("image_generation file_search code_interpreter computer computer_use_preview mcp tool_search programmatic_tool_calling web_search") {
		leaf := `{"type":"` + tool + `","name":"unsupported"}`
		bad = append(bad, add(`"tools":[`+leaf+`]`), add(`"tools":[{"type":"namespace","name":"bad","tools":[`+leaf+`]}]`), input(`{"type":"additional_tools","tools":[`+leaf+`]},{"role":"user","content":"sample"}`))
	}
	for i, body := range bad {
		if !errors.Is(personalStream(p, c, body), ErrPersonalCapability) {
			t.Fatalf("unsupported request %d accepted", i)
		}
	}
}

func TestPersonalResponsesFailureIsolation(t *testing.T) {
	cases := []struct {
		status      int
		raw         string
		want        error
		shape, code string
	}{
		{401, `{"detail":"mock-access-a"}`, ErrPersonalSelection, "detail", ""},
		{403, `{"error":{"code":"subscription_sharing_user_not_eligible","message":"mock-access-a"}}`, ErrPersonalSelection, "error", "subscription_sharing_user_not_eligible"},
		{429, `{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}`, ErrPersonalUsage, "error", "subscription_sharing_usage_limit_exceeded"},
		{503, `{"error":{"code":"subscription_sharing_usage_unavailable"}}`, ErrPersonalBackoff, "error", "subscription_sharing_usage_unavailable"},
		{400, `{"error":{"code":"subscription_sharing_unsupported_capability","param":"tools[1]"}}`, ErrPersonalCapability, "error", "subscription_sharing_unsupported_capability"},
		{307, "", ErrPersonalUnavailable, "http", ""},
		{200, personalDelta + "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"subscription_sharing_usage_limit_exceeded\"}}}\n\n", ErrPersonalUsage, "response.failed", "subscription_sharing_usage_limit_exceeded"},
		{200, personalDelta + "data: {\"type\":\"response.incomplete\"}\n\n", ErrPersonalUnavailable, "response.incomplete", ""},
		{200, personalDelta + "data: {\"type\":\"error\",\"code\":\"subscription_sharing_usage_unavailable\"}\n\n", ErrPersonalBackoff, "error", "subscription_sharing_usage_unavailable"},
		{200, personalDelta + "data: {\"type\":\"error\",\"code\":\"subscription_sharing_invalid_user\"}\n\n", ErrPersonalSelection, "error", "subscription_sharing_invalid_user"},
		{200, personalDelta + "data: {\"type\":\"error\",\"code\":\"subscription_sharing_route_not_supported\"}\n\n", ErrPersonalCapability, "error", "subscription_sharing_route_not_supported"},
	}
	for i, tc := range cases {
		s := personalTestSession("a", 1)
		now := time.Unix(1000, 0)
		posts := 0
		p := personalHarness(&s, func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet {
				return personalDirectory(s.RegistrationID), nil
			}
			posts++
			if posts > 1 {
				return personalReply(200, "text/event-stream", personalCompleted), nil
			}
			res := personalReply(tc.status, "text/event-stream", tc.raw)
			res.Header.Set("Location", "https://other.invalid/")
			return res, nil
		})
		p.now = func() time.Time { return now }
		c := personalList(t, p)
		err := personalStream(p, c, personalExample)
		var failure *PersonalResponseError
		if !errors.Is(err, tc.want) || !errors.As(err, &failure) || failure.Status != tc.status || failure.Code != tc.code || failure.Shape != tc.shape || failure.RequestID != "req_simulated" || posts != 1 || strings.Contains(err.Error(), "mock-access") {
			t.Fatalf("failure isolation case %d", i)
		}
		if tc.status == 400 && failure.Param != "tools[1]" {
			t.Fatal("missing upstream error parameter")
		}
		switch tc.want {
		case ErrPersonalUsage:
			now = now.Add(time.Minute)
			if !errors.Is(personalStream(p, c, personalExample), ErrPersonalUsage) || posts != 1 {
				t.Fatal("usage pause automatically expired")
			}
			s = personalTestSession("b", 2)
			if err := personalStream(p, personalList(t, p), strings.Replace(personalExample, "model-a", "model-b", 1)); err != nil || posts != 2 {
				t.Fatal("unrelated registration also paused")
			}
		case ErrPersonalBackoff:
			if !errors.Is(personalStream(p, c, personalExample), ErrPersonalBackoff) || posts != 1 {
				t.Fatal("backoff not applied")
			}
			now = now.Add(6 * time.Second)
			if err := personalStream(p, c, personalExample); err != nil || posts != 2 {
				t.Fatal("new request after backoff rejected")
			}
		}
	}
}

func TestPersonalResponsesAuthFailureFences(t *testing.T) {
	for _, status := range []int{401, 403} {
		s := personalTestSession("a", 1)
		posts := 0
		p := personalHarness(&s, func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet {
				return personalDirectory("a"), nil
			}
			posts++
			if posts == 1 {
				return personalReply(status, "application/json", `{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}`), nil
			}
			return personalReply(200, "text/event-stream", personalCompleted), nil
		})
		c := personalList(t, p)
		for range 2 {
			if err := personalStream(p, c, personalExample); !errors.Is(err, ErrPersonalSelection) || posts != 1 {
				t.Fatalf("HTTP %d authorized another post or installed a usage hold: %v", status, err)
			}
		}
		s.Generation++
		s.AccessToken = "rotated"
		if err := personalStream(p, personalList(t, p), personalExample); err != nil || posts != 2 {
			t.Fatal("failed to recover with rotated credentials")
		}
	}
}

func TestPersonalResponsesLateAuthFailure(t *testing.T) {
	s := personalTestSession("a", 1)
	var fresh *PersonalCatalog
	var p *personalResponses
	p = personalHarness(&s, func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			return personalDirectory("a"), nil
		}
		if fresh == nil {
			s.Generation++
			s.AccessToken = "rotated"
			fresh = personalList(t, p)
			return personalReply(401, "application/json", `{"detail":"inactive"}`), nil
		}
		return personalReply(200, "text/event-stream", personalCompleted), nil
	})
	if !errors.Is(personalStream(p, personalList(t, p), personalExample), ErrPersonalSelection) {
		t.Fatal("old response not rejected")
	}
	if err := personalStream(p, fresh, personalExample); err != nil {
		t.Fatal("late 401 invalidated the rotated registration")
	}
}

func TestPersonalResponsesRestrictedDiagnostics(t *testing.T) {
	s := personalTestSession("a", 1)
	p := personalHarness(&s, func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			return personalDirectory("a"), nil
		}
		res := personalReply(400, "application/json", `{"error":{"code":"mock-access-a","param":"mock-access-a"}}`)
		res.Header.Set("X-Request-ID", s.AccessToken)
		return res, nil
	})
	err := personalStream(p, personalList(t, p), personalExample)
	var e *PersonalResponseError
	if !errors.As(err, &e) || e.Code != "" || e.Param != "" || e.RequestID != "" {
		t.Fatal("upstream credential echo leaked through public error fields")
	}
}

func TestPersonalResponsesSupportedEvents(t *testing.T) {
	s := personalTestSession("a", 1)
	events := []string{
		`{"type":"response.created","response":{"status":"in_progress","error":null}}`,
		`{"type":"response.reasoning_summary_text.delta","delta":"sample"}`,
		`{"type":"response.function_call_arguments.delta","delta":"{}"}`,
		`{"type":"response.custom_tool_call_input.done","input":"sample"}`,
		`{"type":"response.completed","response":{"status":"completed","error":null}}`,
	}
	p := personalHarness(&s, func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			return personalDirectory("a"), nil
		}
		return personalReply(200, "text/event-stream", "data: "+strings.Join(events, "\n\ndata: ")+"\n\n"), nil
	})
	var emitted []string
	err := p.StreamPersonalResponse(t.Context(), personalList(t, p), "POST", personalPath, []byte(personalExample), func(b []byte) error {
		emitted = append(emitted, string(b))
		return nil
	})
	if err != nil || !slices.Equal(emitted, events) {
		t.Fatal("supported reasoning or local-tool event lost")
	}
}

func TestPersonalResponsesMalformedEvents(t *testing.T) {
	for _, data := range []string{
		`{"type":"response.error","message":"mock-access-a"}`,
		`{"type":"response.unknown","message":"mock-access-a"}`,
		`{"type":"response.output_text.delta","error":{"message":"mock-access-a"}}`,
		`{"type":"response.completed","response":{"error":{"message":"mock-access-a"}}}`,
		`{"type":"response.completed","response":{"status":"failed"}}`,
		`{"type":"response.completed","response":{"status":"incomplete"}}`,
		`{"type":"response.completed","response":false}`,
		`{"type":"response.output_text.delta","delta":"` + "\xff" + `"}`,
	} {
		s := personalTestSession("a", 1)
		posts, emitted := 0, 0
		p := personalHarness(&s, func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet {
				return personalDirectory("a"), nil
			}
			posts++
			return personalReply(200, "text/event-stream", personalDelta+"data: "+data+"\n\n"+personalCompleted), nil
		})
		err := p.StreamPersonalResponse(t.Context(), personalList(t, p), "POST", personalPath, []byte(personalExample), func([]byte) error {
			emitted++
			return nil
		})
		if !errors.Is(err, ErrPersonalInterrupted) || emitted != 1 || posts != 1 {
			t.Error("malformed or failed event emitted, replayed, or accepted as complete")
		}
	}
}

func TestPersonalResponsesInterruptedNeverReplays(t *testing.T) {
	for _, tail := range []string{"", "data: [DONE]\n\n", "event: response.failed\n" + personalCompleted, "data: {\"type\":\"response.completed\",\"type\":\"response.failed\"}\n\n"} {
		s := personalTestSession("a", 1)
		posts, emitted := 0, 0
		p := personalHarness(&s, func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet {
				return personalDirectory("a"), nil
			}
			posts++
			return personalReply(200, "text/event-stream", personalDelta+tail), nil
		})
		c := personalList(t, p)
		err := p.StreamPersonalResponse(context.Background(), c, "POST", personalPath, []byte(personalExample), func([]byte) error {
			emitted++
			s = personalTestSession("b", 2)
			return nil
		})
		if !errors.Is(err, ErrPersonalInterrupted) || emitted != 1 || posts != 1 {
			t.Fatal("interrupted stream retried or marked successful")
		}
	}
}

func TestPersonalResponsesConcurrentRecheck(t *testing.T) {
	// All requests were constructed from A's catalog and now wait for the
	// authoritative pre-send read. Switch while they are blocked.
	var calls atomic.Int32
	var pending sync.WaitGroup
	const n = 100
	pending.Add(n)
	release := make(chan struct{})
	a := personalTestSession("a", 1)
	p := personalHarness(&a, func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return personalDirectory("a"), nil
	})
	c := personalList(t, p)
	p.source = personalSourceFunc(func() database.PersonalSession {
		pending.Done()
		<-release
		return personalTestSession("b", 2)
	})
	results := make(chan error, n)
	for range n {
		go func() { results <- personalStream(p, c, personalExample) }()
	}
	pending.Wait()
	close(release)
	for range n {
		if !errors.Is(<-results, ErrPersonalSelection) {
			t.Fatal("waiting request crossed accounts")
		}
	}
	if calls.Load() != 1 {
		t.Fatal("post-switch request sent")
	}
}

type personalNoNetwork struct{}

func (personalNoNetwork) Refresh(context.Context, database.PersonalGrant) (database.PersonalGrant, error) {
	return database.PersonalGrant{}, errors.New("unexpected renewal")
}

func (personalNoNetwork) Revoke(context.Context, string, string) error { return nil }

func TestPersonalResponsesVaultSelectionAndSignOut(t *testing.T) {
	ctx := t.Context()
	db, err := database.New("sqlite", filepath.Join(t.TempDir(), "private.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	keys := database.PersonalKeys{Current: "k", Keys: map[string][]byte{"k": []byte(strings.Repeat("x", 32))}, Fingerprint: []byte(strings.Repeat("y", 32))}
	v, err := database.NewPersonalVault(ctx, db, "owner", "local", uuid.New().URN(), keys)
	if err != nil {
		t.Fatal(err)
	}
	tc := cache.NewMemory(1)
	defer tc.Close()
	sessions, err := auth.NewPersonalSessions(ctx, v, tc, personalNoNetwork{}, true)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	sends := 0
	p := &personalResponses{source: sessions, enabled: true, mock: personalMockFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "Bearer mock-access-"+id {
			t.Fatal("wrong vault credential")
		}
		if req.Method == http.MethodGet {
			return personalDirectory(id), nil
		}
		sends++
		return personalReply(200, "text/event-stream", personalCompleted), nil
	})}
	var prev *PersonalCatalog
	var chosen database.PersonalReceipt
	for i, registration := range []string{"a", "b"} {
		id = registration
		ticket, err := v.BeginTransfer(ctx, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		g := personalTestSession(id, 1).PersonalGrant
		g.ExpiresAt = time.Now().Add(time.Hour)
		g.RefreshToken, g.IDToken = uuid.NewString(), uuid.NewString()
		chosen, err = v.CommitTransfer(ctx, ticket, id, g)
		if err != nil {
			t.Fatal(err)
		}
		if err = v.SelectRegistration(ctx, chosen.RegistrationID, chosen.Version, int64(i)); err != nil {
			t.Fatal(err)
		}
		if prev != nil && !errors.Is(personalStream(p, prev, personalExample), ErrPersonalSelection) {
			t.Fatal("switched registration inherited old session")
		}
		prev = personalList(t, p)
		if err = personalStream(p, prev, strings.Replace(personalExample, "model-a", "model-"+id, 1)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = sessions.SignOutRegistration(ctx, chosen.RegistrationID, chosen.Version); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(personalStream(p, prev, strings.Replace(personalExample, "model-a", "model-b", 1)), ErrPersonalSelection) || sends != 2 {
		t.Fatal("signed-out selection inferred")
	}
	if n, err := db.CountAll(ctx); err != nil || n != 0 {
		t.Fatal("legacy pool acquired personal registrations")
	}
}
