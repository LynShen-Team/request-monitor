package handoff

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LynShen-Team/request-monitor/internal/identity"
)

// fakeGateway answers the exchange like a gateway (OS-SN10.3): a role for a known code, once.
func fakeGateway(t *testing.T, now func() time.Time) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	used := map[string]bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct{ Code string }
		if r.Method != http.MethodPost || r.URL.Path != "/exchange" || r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&body) != nil || used[body.Code] {
			http.Error(w, `{"error":{"code":"invalid_screen_code"}}`, http.StatusBadRequest)
			return
		}
		used[body.Code] = true
		answer := map[string]any{"expires_at": now().Add(2 * time.Hour).Unix()}
		switch body.Code {
		case "code-admin":
			answer["role"] = "admin"
		case "code-user":
			answer["role"] = "user"
		case "code-short":
			answer["role"] = "user"
			answer["expires_at"] = now().Add(10 * time.Minute).Unix()
		case "code-past":
			answer["role"] = "admin"
			answer["expires_at"] = now().Add(-time.Minute).Unix()
		case "code-owner":
			answer["role"] = "super_admin"
		case "code-redirect":
			http.Redirect(w, r, "/exchange", http.StatusFound)
			return
		default:
			http.Error(w, `{"error":{"code":"invalid_screen_code"}}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func service(t *testing.T, returnURL string) (*Service, *clock, *atomic.Int32) {
	t.Helper()
	c := &clock{t: time.Unix(1_900_000_000, 0)}
	gateway, calls := fakeGateway(t, c.now)
	s, err := New(Config{
		AuthorizeURL: "https://console.example.com/screen/authorize?x=1",
		ExchangeURL:  gateway.URL + "/exchange",
		ReturnURL:    returnURL,
		Session:      time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.now = c.now
	return s, c, calls
}

// jar keeps the cookies of answers like a browser does for one host.
type jar map[string]string

func (j jar) take(response *http.Response) {
	for _, c := range response.Cookies() {
		if c.MaxAge < 0 || c.Value == "" {
			delete(j, c.Name)
		} else {
			j[c.Name] = c.Value
		}
	}
}

func (j jar) request(method, target string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	for name, value := range j {
		r.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	return r
}

func call(handler http.HandlerFunc, r *http.Request, j jar) *http.Response {
	w := httptest.NewRecorder()
	handler(w, r)
	response := w.Result()
	j.take(response)
	return response
}

// start runs /auth/start and returns the state the gateway would receive.
func startHandoff(t *testing.T, s *Service, j jar, next string) string {
	t.Helper()
	response := call(s.HandleStart, j.request("GET", "/auth/start?next="+url.QueryEscape(next)), j)
	if response.StatusCode != http.StatusFound {
		t.Fatalf("start: %d", response.StatusCode)
	}
	location, _ := url.Parse(response.Header.Get("Location"))
	if location.Host != "console.example.com" || location.Path != "/screen/authorize" || location.Query().Get("x") != "1" {
		t.Fatalf("start goes to %s", location)
	}
	if location.Query().Get("return_to") != s.cfg.ReturnURL {
		t.Fatalf("return_to: %s", location)
	}
	state := location.Query().Get("state")
	if len(state) != 43 || j[s.StateCookie()] != state {
		t.Fatalf("state %q, cookie %q", state, j[s.StateCookie()])
	}
	return state
}

func back(s *Service, j jar, query string) *http.Response {
	return call(s.HandleCallback, j.request("GET", "/auth/callback?"+query), j)
}

func roleOf(s *Service, j jar) (identity.Role, bool) {
	return s.Role(j.request("GET", "/api/identity"))
}

func TestACodeSignsInWithTheRoleOnly(t *testing.T) {
	s, c, _ := service(t, "https://screen.example.com/auth/callback")
	j := jar{}
	state := startHandoff(t, s, j, "/?range=24h")
	response := back(s, j, "code=code-admin&state="+state)
	if response.StatusCode != http.StatusSeeOther || response.Header.Get("Location") != "/?range=24h" {
		t.Fatalf("callback: %d %s", response.StatusCode, response.Header.Get("Location"))
	}
	if role, ok := roleOf(s, j); !ok || role != identity.Admin {
		t.Fatalf("role %v %v", role, ok)
	}
	// OS-SN10.5: over https the cookies are Secure, HttpOnly, Lax, and carry the __Host- prefix.
	for _, cookie := range response.Cookies() {
		if !strings.HasPrefix(cookie.Name, "__Host-") || !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Domain != "" {
			t.Errorf("cookie %+v", cookie)
		}
	}
	if _, ok := j[s.StateCookie()]; ok {
		t.Error("the state cookie stays after the callback")
	}
	// The sign-in lasts session_minutes at most, though the gateway allowed two hours.
	var maxAge int
	for _, cookie := range response.Cookies() {
		if cookie.Name == s.SessionCookie() {
			maxAge = cookie.MaxAge
		}
	}
	if maxAge != 3600 {
		t.Fatalf("session Max-Age %d", maxAge)
	}
	// Only the digest of the session is kept.
	for key := range s.sessions {
		if string(key[:]) == j[s.SessionCookie()] {
			t.Fatal("the session value is kept as is")
		}
	}
	c.t = c.t.Add(time.Hour)
	if _, ok := roleOf(s, j); ok {
		t.Fatal("a sign-in outlived session_minutes")
	}

	// The gateway's earlier expiry wins.
	j = jar{}
	state = startHandoff(t, s, j, "/")
	back(s, j, "code=code-short&state="+state)
	if role, ok := roleOf(s, j); !ok || role != identity.User {
		t.Fatalf("a user: %v %v", role, ok)
	}
	c.t = c.t.Add(10 * time.Minute)
	if _, ok := roleOf(s, j); ok {
		t.Fatal("a sign-in outlived the gateway's expires_at")
	}
}

func TestAnythingButAGoodCodeIsAGuest(t *testing.T) {
	s, _, calls := service(t, "https://screen.example.com/auth/callback")
	for _, query := range []string{
		"error=login_required",
		"",
		"code=code-unknown",
		"code=code-past",
		"code=code-owner",
		"code=code-redirect",
	} {
		j := jar{}
		state := startHandoff(t, s, j, "/x")
		response := back(s, j, query+"&state="+state)
		if response.StatusCode != http.StatusSeeOther || response.Header.Get("Location") != "/x" {
			t.Errorf("%q: %d %s", query, response.StatusCode, response.Header.Get("Location"))
		}
		if _, ok := roleOf(s, j); ok {
			t.Errorf("%q signed in", query)
		}
		// OS-SN10.4: the tried mark keeps a guest from bouncing to the gateway on each load.
		if j[s.TriedCookie()] == "" || s.AutoStart(j.request("GET", "/")) {
			t.Errorf("%q: no tried mark", query)
		}
	}
	// An error answer never reaches the exchange.
	before := calls.Load()
	j := jar{}
	state := startHandoff(t, s, j, "/")
	back(s, j, "error=login_required&state="+state)
	if calls.Load() != before {
		t.Error("an error answer was exchanged")
	}
}

func TestTheStateTiesTheCallbackToItsBrowser(t *testing.T) {
	s, c, calls := service(t, "https://screen.example.com/auth/callback")
	victim, attacker := jar{}, jar{}
	attackerState := startHandoff(t, s, attacker, "/")
	startHandoff(t, s, victim, "/")
	before := calls.Load()
	// A code meant for one browser, brought to another, signs nobody in and is not exchanged.
	for _, query := range []string{
		"code=code-admin&state=" + attackerState,
		"code=code-admin",
		"code=code-admin&state=forged",
	} {
		response := back(s, victim, query)
		if response.StatusCode != http.StatusSeeOther || response.Header.Get("Location") != "/" {
			t.Errorf("%q: %d %s", query, response.StatusCode, response.Header.Get("Location"))
		}
		if _, ok := roleOf(s, victim); ok {
			t.Errorf("%q signed the other browser in", query)
		}
	}
	if calls.Load() != before {
		t.Fatal("a code without its state was exchanged")
	}
	// A state is good once, and for 5 minutes.
	j := jar{}
	state := startHandoff(t, s, j, "/")
	back(s, j, "code=code-user&state="+state)
	j[s.StateCookie()] = state
	delete(j, s.SessionCookie())
	back(s, j, "code=code-admin&state="+state)
	if j[s.SessionCookie()] != "" {
		t.Fatal("a state was used twice")
	}
	j = jar{}
	state = startHandoff(t, s, j, "/")
	c.t = c.t.Add(5 * time.Minute)
	back(s, j, "code=code-admin&state="+state)
	if j[s.SessionCookie()] != "" {
		t.Fatal("a stale state signed in")
	}
}

func TestPageLoadsHandOffOnlyAtTheTopLevel(t *testing.T) {
	s, _, _ := service(t, "http://127.0.0.1:18787/auth/callback")
	if s.SessionCookie() != "request_monitor_session" {
		t.Fatalf("over http the names lack the prefix: %s", s.SessionCookie())
	}
	page := func(target string, headers map[string]string, j jar) bool {
		r := j.request("GET", target)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		return s.AutoStart(r)
	}
	if !page("/", nil, jar{}) || !page("/", map[string]string{"Sec-Fetch-Dest": "document"}, jar{}) {
		t.Fatal("a page load must hand off")
	}
	for label, refused := range map[string]bool{
		"the embed page":  page("/embed", nil, jar{}),
		"embed=1":         page("/?embed=1", nil, jar{}),
		"a frame":         page("/", map[string]string{"Sec-Fetch-Dest": "iframe"}, jar{}),
		"a tried visitor": page("/", nil, jar{s.TriedCookie(): "1"}),
		"a HEAD":          s.AutoStart(httptest.NewRequest("HEAD", "/", nil)),
		"no hand-off":     (*Service)(nil).AutoStart(httptest.NewRequest("GET", "/", nil)),
	} {
		if refused {
			t.Errorf("%s handed off", label)
		}
	}
	j := jar{}
	state := startHandoff(t, s, j, "/")
	back(s, j, "code=code-user&state="+state)
	if page("/", nil, j) {
		t.Fatal("a signed-in visitor handed off again")
	}
}

func TestNextStaysOnThisService(t *testing.T) {
	for next, want := range map[string]string{
		"/":                        "/",
		"/?range=7d":               "/?range=7d",
		"":                         "/",
		"https://evil.example":     "/",
		"//evil.example/x":         "/",
		"/\\evil.example":          "/",
		"x":                        "/",
		"/a\r\nb":                  "/",
		strings.Repeat("/a", 2000): "/",
	} {
		if got := safeNext(next); got != want {
			t.Errorf("next %q: %q, want %q", next, got, want)
		}
	}
}

func TestTheStoresAreBounded(t *testing.T) {
	s, _, _ := service(t, "https://screen.example.com/auth/callback")
	for i := 0; i < maxOpen+5; i++ {
		s.Start(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), "/")
	}
	if len(s.starts) > maxOpen {
		t.Fatalf("%d open states", len(s.starts))
	}
}
