// Package handoff signs a visitor in from a one-time code that the gateway hands over through the
// browser (spec OS-SN10). The gateway's own session never reaches the service: the service learns
// a role and an expiry, and keeps a short sign-in of its own.
package handoff

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/LynShen-Team/request-monitor/internal/identity"
)

const (
	// CallbackPath is where the gateway sends the browser back (OS-SN10.3).
	CallbackPath = "/auth/callback"
	// StartPath starts a hand-off on request (OS-SN10.1).
	StartPath = "/auth/start"

	stateTTL        = 5 * time.Minute
	triedTTL        = 2 * time.Minute
	exchangeTimeout = 3 * time.Second
	maxOpen         = 10000
	maxNext         = 2048
)

// Config is the [handoff] section, checked by the configuration (OS-SC4).
type Config struct {
	AuthorizeURL string
	ExchangeURL  string
	ReturnURL    string
	// Session is the longest sign-in; the gateway's expires_at may end it sooner.
	Session time.Duration
}

type start struct {
	next    string
	created time.Time
}

type session struct {
	role    identity.Role
	expires time.Time
}

// Service runs the hand-off. Its state lives in memory: a restart ends every sign-in, and the
// next page load hands off again.
type Service struct {
	cfg       Config
	authorize *url.URL
	secure    bool
	client    *http.Client
	now       func() time.Time

	mu       sync.Mutex
	starts   map[string]start
	sessions map[[sha256.Size]byte]session
}

// New returns the hand-off of cfg; the URLs were checked when the configuration was read.
func New(cfg Config) (*Service, error) {
	authorize, err := url.Parse(cfg.AuthorizeURL)
	if err != nil {
		return nil, fmt.Errorf("handoff: authorize_url: %w", err)
	}
	ret, err := url.Parse(cfg.ReturnURL)
	if err != nil {
		return nil, fmt.Errorf("handoff: return_url: %w", err)
	}
	if cfg.Session <= 0 {
		cfg.Session = time.Hour
	}
	return &Service{
		cfg:       cfg,
		authorize: authorize,
		secure:    ret.Scheme == "https",
		client: &http.Client{
			Timeout: exchangeTimeout,
			// The code goes to the configured gateway and nowhere else: no proxy from the
			// environment, and no redirect is followed.
			Transport:     &http.Transport{Proxy: nil, MaxIdleConns: 4, IdleConnTimeout: time.Minute, TLSHandshakeTimeout: exchangeTimeout, ResponseHeaderTimeout: exchangeTimeout},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now:      time.Now,
		starts:   map[string]start{},
		sessions: map[[sha256.Size]byte]session{},
	}, nil
}

// cookie names a cookie of OS-SN10.5: with the `__Host-` prefix over https.
func (s *Service) cookie(name string) string {
	if s.secure {
		return "__Host-" + name
	}
	return name
}

// SessionCookie, StateCookie, and TriedCookie are the names of the three cookies.
func (s *Service) SessionCookie() string { return s.cookie("request_monitor_session") }
func (s *Service) StateCookie() string   { return s.cookie("request_monitor_handoff") }
func (s *Service) TriedCookie() string   { return s.cookie("request_monitor_tried") }

func (s *Service) setCookie(w http.ResponseWriter, name, value string, maxAge time.Duration) {
	seconds := int(maxAge / time.Second)
	if maxAge <= 0 {
		seconds = -1
	}
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: seconds, HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode})
}

func random() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// Role is the role of the visitor's hand-off session; ok is false without a live one (OS-SN10.6).
func (s *Service) Role(r *http.Request) (identity.Role, bool) {
	if s == nil {
		return identity.Guest, false
	}
	c, err := r.Cookie(s.SessionCookie())
	if err != nil || c.Value == "" || len(c.Value) > 128 {
		return identity.Guest, false
	}
	key := sha256.Sum256([]byte(c.Value))
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.sessions[key]
	if !ok {
		return identity.Guest, false
	}
	if !s.now().Before(e.expires) {
		delete(s.sessions, key)
		return identity.Guest, false
	}
	return e.role, true
}

// AutoStart reports whether a page load starts a hand-off (OS-SN10.1, OS-SN10.4): the caller
// checked that the request serves the page.
func (s *Service) AutoStart(r *http.Request) bool {
	if s == nil || r.Method != http.MethodGet {
		return false
	}
	if r.URL.Path == "/embed" || r.URL.Path == "/embed/" || r.URL.Query().Get("embed") == "1" {
		return false
	}
	if dest := r.Header.Get("Sec-Fetch-Dest"); dest != "" && dest != "document" {
		return false
	}
	if _, ok := s.Role(r); ok {
		return false
	}
	if c, err := r.Cookie(s.TriedCookie()); err == nil && c.Value != "" {
		return false
	}
	return true
}

// safeNext keeps a path of this service and drops anything else (OS-SN10.1).
func safeNext(next string) string {
	if next == "" || len(next) > maxNext || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.ContainsAny(next, "\\\r\n") {
		return "/"
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return "/"
	}
	return next
}

// Start sends the browser to the gateway (OS-SN10.1). next is where the callback returns to.
func (s *Service) Start(w http.ResponseWriter, r *http.Request, next string) {
	state := random()
	now := s.now()
	s.mu.Lock()
	for k, v := range s.starts {
		if now.Sub(v.created) >= stateTTL {
			delete(s.starts, k)
		}
	}
	for len(s.starts) >= maxOpen {
		oldest, first := "", true
		var at time.Time
		for k, v := range s.starts {
			if first || v.created.Before(at) {
				oldest, at, first = k, v.created, false
			}
		}
		delete(s.starts, oldest)
	}
	s.starts[state] = start{next: safeNext(next), created: now}
	s.mu.Unlock()

	target := *s.authorize
	query := target.Query()
	query.Set("return_to", s.cfg.ReturnURL)
	query.Set("state", state)
	target.RawQuery = query.Encode()
	s.setCookie(w, s.StateCookie(), state, stateTTL)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target.String(), http.StatusFound)
}

// HandleStart is `GET /auth/start?next=<path>`; it ignores the tried mark.
func (s *Service) HandleStart(w http.ResponseWriter, r *http.Request) {
	s.Start(w, r, r.URL.Query().Get("next"))
}

// HandleCallback is `GET /auth/callback` (OS-SN10.3, OS-SN10.4).
func (s *Service) HandleCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	query := r.URL.Query()
	state := query.Get("state")
	s.setCookie(w, s.StateCookie(), "", 0)

	var next string
	ok := false
	if c, err := r.Cookie(s.StateCookie()); err == nil && state != "" && c.Value == state {
		s.mu.Lock()
		if open, found := s.starts[state]; found {
			delete(s.starts, state)
			if s.now().Sub(open.created) < stateTTL {
				next, ok = open.next, true
			}
		}
		s.mu.Unlock()
	}
	if !ok {
		// Not started by this browser, or too late: nobody signs in.
		s.setCookie(w, s.TriedCookie(), "1", triedTTL)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	code := query.Get("code")
	if query.Get("error") != "" || code == "" || len(code) > 512 {
		s.setCookie(w, s.TriedCookie(), "1", triedTTL)
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), exchangeTimeout)
	role, expires, signed := s.exchange(ctx, code)
	cancel()
	if !signed {
		s.setCookie(w, s.TriedCookie(), "1", triedTTL)
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	if limit := s.now().Add(s.cfg.Session); expires.After(limit) {
		expires = limit
	}
	id := random()
	key := sha256.Sum256([]byte(id))
	s.mu.Lock()
	now := s.now()
	if len(s.sessions) >= maxOpen {
		for k, v := range s.sessions {
			if !now.Before(v.expires) {
				delete(s.sessions, k)
			}
		}
		for len(s.sessions) >= maxOpen {
			var oldest [sha256.Size]byte
			first := true
			var at time.Time
			for k, v := range s.sessions {
				if first || v.expires.Before(at) {
					oldest, at, first = k, v.expires, false
				}
			}
			delete(s.sessions, oldest)
		}
	}
	s.sessions[key] = session{role: role, expires: expires}
	s.mu.Unlock()
	s.setCookie(w, s.SessionCookie(), id, expires.Sub(now))
	s.setCookie(w, s.TriedCookie(), "", 0)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// exchange trades a code at the gateway. Only `200` with role `admin` or `user` and a future
// `expires_at` signs in (OS-SN10.3).
func (s *Service) exchange(ctx context.Context, code string) (identity.Role, time.Time, bool) {
	body, err := json.Marshal(map[string]string{"code": code})
	if err != nil {
		return identity.Guest, time.Time{}, false
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.ExchangeURL, bytes.NewReader(body))
	if err != nil {
		return identity.Guest, time.Time{}, false
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := s.client.Do(request)
	if err != nil {
		return identity.Guest, time.Time{}, false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return identity.Guest, time.Time{}, false
	}
	var answer struct {
		Role      string `json:"role"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&answer); err != nil {
		return identity.Guest, time.Time{}, false
	}
	var role identity.Role
	switch answer.Role {
	case "admin":
		role = identity.Admin
	case "user":
		role = identity.User
	default:
		return identity.Guest, time.Time{}, false
	}
	expires := time.Unix(answer.ExpiresAt, 0)
	if !s.now().Before(expires) {
		return identity.Guest, time.Time{}, false
	}
	return role, expires, true
}
