package api_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/LynShen-Team/request-monitor/internal/api"
	"github.com/LynShen-Team/request-monitor/internal/config"
	"github.com/LynShen-Team/request-monitor/internal/devseed"
	"github.com/LynShen-Team/request-monitor/internal/gateway/lynshen"
	"github.com/LynShen-Team/request-monitor/internal/handoff"
	"github.com/LynShen-Team/request-monitor/internal/identity"
	"github.com/LynShen-Team/request-monitor/internal/testenv"
	"github.com/LynShen-Team/request-monitor/internal/webui"
)

// exchangeGateway trades a code for a role like a gateway that serves the hand-off (OS-SN10.3).
func exchangeGateway(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Code string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		role := map[string]string{"code-admin": "admin", "code-user": "user"}[body.Code]
		if r.Method != http.MethodPost || role == "" {
			http.Error(w, `{"error":{"code":"invalid_screen_code"}}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"role": role, "expires_at": time.Now().Add(2 * time.Hour).Unix()})
	}))
	t.Cleanup(server.Close)
	return server
}

// handedOff is a server with [handoff], and with the gateway credential of OS-SN2 when apiURL is
// set (the transition of OS-SN11).
func handedOff(t *testing.T, env *testenv.Env, apiURL string) *api.Server {
	t.Helper()
	h, err := handoff.New(handoff.Config{
		AuthorizeURL: "https://console.example.com/screen/authorize",
		ExchangeURL:  exchangeGateway(t).URL + "/exchange",
		ReturnURL:    "https://screen.example.com/auth/callback",
		Session:      time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	var verifier identity.Verifier
	if apiURL != "" {
		v, err := lynshen.NewVerifier(apiURL)
		if err != nil {
			t.Fatal(err)
		}
		verifier = v
	}
	cfg := &config.Config{Listen: "127.0.0.1:8787"}
	cfg.Geo.MinClients = 3
	return api.New(api.Options{
		Config:      cfg,
		Screen:      env.Screen,
		Identity:    identity.New(verifier),
		Handoff:     h,
		Adapter:     env.Adapter,
		Geo:         env.Geo,
		GeoReady:    true,
		Backfilling: env.Ingest.Backfilling,
		Web:         webui.Dist(),
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

func cookieHeader(cookies []*http.Cookie) string {
	var parts []string
	for _, c := range cookies {
		if c.MaxAge >= 0 && c.Value != "" {
			parts = append(parts, c.Name+"="+c.Value)
		}
	}
	return strings.Join(parts, "; ")
}

// signIn runs a page load, the gateway's return with code, and the callback; it returns the
// Cookie header the browser then sends.
func signIn(t *testing.T, s *api.Server, code string) string {
	t.Helper()
	response, _ := get(t, s, "GET", "/?range=24h", nil)
	if response.StatusCode != http.StatusFound {
		t.Fatalf("a page load without a sign-in: %d", response.StatusCode)
	}
	to, _ := url.Parse(response.Header.Get("Location"))
	if to.Host != "console.example.com" || to.Query().Get("return_to") != "https://screen.example.com/auth/callback" {
		t.Fatalf("handed off to %s", to)
	}
	state := to.Query().Get("state")
	query := "state=" + url.QueryEscape(state)
	if code != "" {
		query += "&code=" + code
	} else {
		query += "&error=login_required"
	}
	back, _ := get(t, s, "GET", "/auth/callback?"+query, map[string]string{"Cookie": cookieHeader(response.Cookies())})
	if back.StatusCode != http.StatusSeeOther || back.Header.Get("Location") != "/?range=24h" {
		t.Fatalf("callback: %d %s", back.StatusCode, back.Header.Get("Location"))
	}
	return cookieHeader(back.Cookies())
}

// OS-SN10: the role comes from the hand-off; the gateway's session never reaches the service.
func TestTheHandoffGivesTheRole(t *testing.T) {
	env := testenv.New(t, testenv.Options{Days: 2, PerDay: 6000, BackfillDays: 1})
	s := handedOff(t, env, "")
	secret := devseed.RestrictedChannelNames()[0]

	admin := map[string]string{"Cookie": signIn(t, s, "code-admin")}
	if !strings.HasPrefix(admin["Cookie"], "__Host-request_monitor_session=") {
		t.Fatalf("the sign-in cookie: %q", admin["Cookie"])
	}
	_, body := get(t, s, "GET", "/api/identity", admin)
	if !strings.Contains(body, `"role":"admin"`) || !strings.Contains(body, `"handoff":true`) {
		t.Fatalf("identity of a handed-off admin: %s", body)
	}
	if _, body := get(t, s, "GET", "/api/topology", admin); !strings.Contains(body, secret) {
		t.Fatal("a handed-off admin does not receive the restricted Channel names")
	}
	// A signed-in visitor loads the page without another trip to the gateway.
	if response, _ := get(t, s, "GET", "/", admin); response.StatusCode != http.StatusOK {
		t.Fatalf("the page for a signed-in admin: %d", response.StatusCode)
	}

	user := map[string]string{"Cookie": signIn(t, s, "code-user")}
	if _, body := get(t, s, "GET", "/api/identity", user); !strings.Contains(body, `"role":"user"`) {
		t.Fatalf("identity of a handed-off user: %s", body)
	}
	if _, body := get(t, s, "GET", "/api/topology", user); strings.Contains(body, secret) {
		t.Fatal("a user received the restricted Channel names")
	}

	// A guest is sent once, then keeps the restricted view without bouncing (OS-SN10.4).
	guest := map[string]string{"Cookie": signIn(t, s, "")}
	if response, _ := get(t, s, "GET", "/", guest); response.StatusCode != http.StatusOK {
		t.Fatalf("a tried guest was sent to the gateway again: %d", response.StatusCode)
	}
	if _, body := get(t, s, "GET", "/api/topology", guest); strings.Contains(body, secret) {
		t.Fatal("a guest received the restricted Channel names")
	}

	// The embed page, a frame, and the API never leave for the gateway.
	for _, request := range []struct {
		path    string
		headers map[string]string
	}{
		{"/embed", nil},
		{"/?embed=1", nil},
		{"/", map[string]string{"Sec-Fetch-Dest": "iframe"}},
		{"/api/identity", nil},
	} {
		if response, _ := get(t, s, "GET", request.path, request.headers); response.StatusCode != http.StatusOK {
			t.Errorf("%s %v: %d", request.path, request.headers, response.StatusCode)
		}
	}
}

// OS-SN11: during the move both ways identify; without [handoff] /auth/ does not exist.
func TestTheGatewaySessionStillWorksDuringTheMove(t *testing.T) {
	env := testenv.New(t, testenv.Options{Days: 2, PerDay: 6000, BackfillDays: 1})
	gateway := fakeGateway(t)
	s := handedOff(t, env, gateway.URL)
	if got := whoIs(t, s, map[string]string{"Cookie": "monoize_session=session-admin"}); got.Role != "admin" {
		t.Fatalf("the gateway session during the move: %+v", got)
	}
	// The hand-off session comes first.
	cookie := signIn(t, s, "code-user")
	if got := whoIs(t, s, map[string]string{"Cookie": cookie + "; monoize_session=session-admin"}); got.Role != "user" {
		t.Fatalf("the hand-off session must decide: %+v", got)
	}

	plain := identified(t, env, gateway.URL, &config.Config{})
	for _, path := range []string{"/auth/start", "/auth/callback?code=code-admin&state=x"} {
		if response, _ := get(t, plain, "GET", path, nil); response.StatusCode != http.StatusNotFound {
			t.Errorf("%s without [handoff]: %d", path, response.StatusCode)
		}
	}
	if response, _ := get(t, plain, "GET", "/", nil); response.StatusCode != http.StatusOK {
		t.Fatalf("the page without [handoff]: %d", response.StatusCode)
	}
	if _, body := get(t, plain, "GET", "/api/identity", nil); strings.Contains(body, "handoff") {
		t.Fatalf("identity without [handoff]: %s", body)
	}
}
