// Package gemini authorizes a single owner's Gemini connection to one MCP resource.
// No account or password database: the owner approves the OAuth grant on the host.
package gemini

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	pairingTTL = 10 * time.Minute
	accessTTL  = time.Hour
	refreshTTL = 30 * 24 * time.Hour
)

//go:embed consent.html
var consentHTML string
var consent = template.Must(template.New("consent").Parse(consentHTML))

// Restrict registration to Google's account-linking endpoints. After registration
// even a different Google callback must not be substituted in the OAuth flow.
var googleRedirect = regexp.MustCompile(`^https://oauth-redirect(-sandbox|-test)?\.googleusercontent\.com/[ar]/[a-zA-Z0-9._~-]+$`)
var verifier = regexp.MustCompile(`^[a-zA-Z0-9._~-]{43,128}$`)

type client struct {
	ID         string
	Method     string
	SecretHash string
	Redirects  []string
	Registered time.Time
}

type approval struct {
	client                        client
	codeHash, redirect, challenge string
	pairHash                      string
	expires                       time.Time
}

type grant struct {
	Binding                   string
	Client                    client
	AccessHash, RefreshHash   string
	AccessUntil, RefreshUntil time.Time
}

type gateway struct {
	origin, dir, binding, permissions string
	resources                         map[string]http.Handler
	mu                                sync.Mutex
	pending                           map[string]client
	approved                          approval
}

func digest(s string) string {
	h := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

func matches(secret, hash string) bool {
	return secret != "" && subtle.ConstantTimeCompare([]byte(digest(secret)), []byte(hash)) == 1
}

// Only the local CLI receives the plaintext code. The file is consumed once.
func Pair(dir string) (string, error) {
	code := rand.Text()
	return code, save(dir, "pair.json", digest(code))
}

func Revoke(dir string) error {
	for _, file := range []string{"pair.json", "approved.json", "grant.json"} {
		if err := os.Remove(filepath.Join(dir, file)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func save(dir, name string, value any) error {
	f, err := os.CreateTemp(dir, ".oauth-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(value)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	return os.Rename(f.Name(), filepath.Join(dir, name))
}

func (g *gateway) consume(code string) bool {
	path := filepath.Join(g.dir, "pair.json")
	info, err := os.Stat(path)
	if err != nil || time.Since(info.ModTime()) > pairingTTL {
		return false
	}
	b, err := os.ReadFile(path)
	var hash string
	return err == nil && json.Unmarshal(b, &hash) == nil && matches(code, hash) &&
		os.Rename(path, filepath.Join(g.dir, "approved.json")) == nil
}

// Read the active grant on each request so a local revocation takes effect
// without restarting the gateway. Never store bearer or refresh tokens.
func (g *gateway) current() grant {
	var v grant
	b, err := os.ReadFile(filepath.Join(g.dir, "grant.json"))
	if err != nil || json.Unmarshal(b, &v) != nil || g.resources[v.Binding] == nil || !time.Now().Before(v.RefreshUntil) {
		return grant{}
	}
	return v
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	respond(w, status, map[string]string{"error": msg})
}

// PriorAccess keeps an existing grant usable only with its original tool set.
// Refresh never upgrades a grant. Only a new pairing can change its binding.
type PriorAccess struct {
	Permissions string
	Handler     http.Handler
}

// Handler is intended for a loopback-only listener behind an HTTPS reverse proxy.
// The issuer is pinned to local configuration, never inferred from forwarded headers.
func Handler(origin, dir, target, permissions string, mcp http.Handler, prior ...PriorAccess) (http.Handler, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || origin != "https://"+u.Host {
		return nil, errors.New("public-url must be an HTTPS origin without path, credentials or query")
	}
	binding := func(scope string) string { return digest(origin + "\x00" + target + "\x00" + scope) }
	g := &gateway{origin: origin, dir: dir, binding: binding(permissions),
		resources:   map[string]http.Handler{binding(permissions): mcp},
		permissions: permissions, pending: make(map[string]client)}
	for _, old := range prior {
		g.resources[binding(old.Permissions)] = old.Handler
	}
	mux := http.NewServeMux()
	resource := func(w http.ResponseWriter, r *http.Request) {
		respond(w, 200, map[string]any{
			"resource": origin + "/mcp", "authorization_servers": []string{origin},
			"bearer_methods_supported": []string{"header"}, "scopes_supported": []string{"mcp"},
		})
	}
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", resource)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", resource)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		respond(w, 200, map[string]any{
			"issuer": origin, "authorization_endpoint": origin + "/authorize", "token_endpoint": origin + "/token",
			"registration_endpoint": origin + "/register", "revocation_endpoint": origin + "/revoke",
			"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported": []string{"S256"}, "scopes_supported": []string{"mcp"},
			"token_endpoint_auth_methods_supported": []string{"none", "client_secret_basic", "client_secret_post"},
		})
	})
	mux.HandleFunc("POST /register", g.register)
	mux.HandleFunc("GET /authorize", g.authorize)
	mux.HandleFunc("POST /authorize", g.authorize)
	mux.HandleFunc("POST /token", g.token)
	mux.HandleFunc("POST /revoke", g.token)
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		scheme, key, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		g.mu.Lock()
		v := g.current()
		g.mu.Unlock()
		if !strings.EqualFold(scheme, "Bearer") || !time.Now().Before(v.AccessUntil) || !matches(key, v.AccessHash) {
			challenge := `Bearer resource_metadata="` + origin + `/.well-known/oauth-protected-resource/mcp", scope="mcp"`
			if strings.EqualFold(scheme, "Bearer") && key != "" {
				challenge += `, error="invalid_token"`
			}
			w.Header().Set("WWW-Authenticate", challenge)
			fail(w, 401, "invalid_token")
			return
		}
		g.resources[v.Binding].ServeHTTP(w, r)
	})

	limiter := rate.NewLimiter(5, 30)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		// Consent POSTs need the browser's same-origin Origin header.
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; style-src 'unsafe-inline'")
		if !strings.EqualFold(r.Host, u.Host) || (r.TLS == nil && r.Header.Get("X-Forwarded-Proto") != "https") {
			http.Error(w, "HTTPS and configured host required", 403)
			return
		}
		if origins := r.Header.Values("Origin"); len(origins) > 0 && (len(origins) != 1 || origins[0] != origin) {
			http.Error(w, "untrusted origin", 403)
			return
		}
		if r.URL.Path != "/mcp" {
			if !limiter.Allow() {
				fail(w, 429, "slow_down")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		}
		mux.ServeHTTP(w, r)
	}), nil
}

func (g *gateway) register(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Redirects []string `json:"redirect_uris"`
		Method    string   `json:"token_endpoint_auth_method"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Redirects) == 0 || len(req.Redirects) > 12 {
		fail(w, 400, "invalid_client_metadata")
		return
	}
	for _, redirect := range req.Redirects {
		if !googleRedirect.MatchString(redirect) || strings.HasSuffix(redirect, "/.") || strings.HasSuffix(redirect, "/..") {
			fail(w, 400, "invalid_redirect_uri")
			return
		}
	}
	if req.Method == "" {
		req.Method = "client_secret_basic"
	}
	if req.Method != "none" && req.Method != "client_secret_basic" && req.Method != "client_secret_post" {
		fail(w, 400, "invalid_client_metadata")
		return
	}
	c := client{ID: rand.Text(), Registered: time.Now(), Method: req.Method, Redirects: req.Redirects}
	result := map[string]any{"client_id": c.ID, "client_id_issued_at": c.Registered.Unix(), "redirect_uris": c.Redirects,
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
		"token_endpoint_auth_method": c.Method, "scope": "mcp"}
	if c.Method != "none" {
		secret := rand.Text()
		c.SecretHash = digest(secret)
		result["client_secret"], result["client_secret_expires_at"] = secret, 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, c := range g.pending {
		if time.Since(c.Registered) > time.Hour {
			delete(g.pending, id)
		}
	}
	if len(g.pending) >= 128 {
		fail(w, 429, "temporarily_unavailable")
		return
	}
	g.pending[c.ID] = c
	respond(w, 201, result)
}

func (g *gateway) validTarget(p url.Values) bool {
	return len(p["resource"]) <= 1 && (p.Get("resource") == "" || p.Get("resource") == g.origin+"/mcp") &&
		len(p["scope"]) <= 1 && (p.Get("scope") == "" || p.Get("scope") == "mcp")
}

func (g *gateway) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	challenge := q.Get("code_challenge")
	hash, err := base64.RawURLEncoding.Strict().DecodeString(challenge)
	if !g.validTarget(q) || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" ||
		err != nil || len(hash) != 32 || len(challenge) != 43 || len(q.Get("state")) > 4096 {
		fail(w, 400, "invalid_request")
		return
	}
	if r.Method == "POST" && (r.Header.Get("Origin") != g.origin || r.ParseForm() != nil) {
		fail(w, 403, "access_denied")
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	c, ok := g.pending[q.Get("client_id")]
	if !ok || time.Since(c.Registered) > time.Hour {
		c = g.current().Client
	}
	redirect := q.Get("redirect_uri")
	if c.ID == "" || c.ID != q.Get("client_id") || !slices.Contains(c.Redirects, redirect) {
		fail(w, 400, "invalid_client")
		return
	}
	pair := strings.TrimSpace(r.PostForm.Get("pairing_code"))
	if r.Method == "GET" || !g.consume(pair) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.Method == "POST" {
			w.WriteHeader(403)
		}
		_ = consent.Execute(w, map[string]any{"Permissions": g.permissions, "Retry": r.Method == "POST"})
		return
	}
	code := rand.Text()
	g.approved = approval{client: c, codeHash: digest(code), redirect: redirect, challenge: challenge,
		pairHash: digest(pair), expires: time.Now().Add(time.Minute)}
	values := url.Values{"code": {code}, "iss": {g.origin}}
	if state := q.Get("state"); state != "" {
		values.Set("state", state)
	}
	http.Redirect(w, r, redirect+"?"+values.Encode(), http.StatusSeeOther)
}

func (c client) authenticates(r *http.Request) bool {
	id, secret, basic := r.BasicAuth()
	if !basic {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if c.ID == "" || id != c.ID {
		return false
	}
	switch c.Method {
	case "none":
		return !basic && secret == ""
	case "client_secret_basic":
		return basic && matches(secret, c.SecretHash)
	case "client_secret_post":
		return !basic && matches(secret, c.SecretHash)
	}
	return false
}

// Only retain the most recent result. Never log form data or credentials.
func (g *gateway) refreshStatus(result string) {
	_ = save(g.dir, "refresh-status.json", map[string]any{"at": time.Now().UTC(), "result": result})
}

func (g *gateway) token(w http.ResponseWriter, r *http.Request) {
	if r.ParseForm() != nil || !g.validTarget(r.PostForm) {
		fail(w, 400, "invalid_request")
		return
	}
	p := r.PostForm
	g.mu.Lock()
	defer g.mu.Unlock()
	var v grant
	if r.URL.Path == "/revoke" {
		v = g.current()
		if v.Client.authenticates(r) && (matches(p.Get("token"), v.AccessHash) || matches(p.Get("token"), v.RefreshHash)) {
			if err := os.Remove(filepath.Join(g.dir, "grant.json")); err != nil {
				fail(w, 500, "server_error")
				return
			}
		}
		w.WriteHeader(200)
		return
	}
	var refresh string
	switch p.Get("grant_type") {
	case "authorization_code":
		a := g.approved
		proof := p.Get("code_verifier")
		if !time.Now().Before(a.expires) || !matches(p.Get("code"), a.codeHash) || !a.client.authenticates(r) ||
			p.Get("redirect_uri") != a.redirect || !verifier.MatchString(proof) || !matches(proof, a.challenge) {
			fail(w, 400, "invalid_grant")
			return
		}
		// Local revocation must also invalidate a code waiting for exchange.
		path := filepath.Join(g.dir, "approved.json")
		b, err := os.ReadFile(path)
		var hash string
		if err != nil || json.Unmarshal(b, &hash) != nil || hash != a.pairHash || os.Remove(path) != nil {
			fail(w, 400, "invalid_grant")
			return
		}
		g.approved = approval{}
		delete(g.pending, a.client.ID)
		v = grant{Binding: g.binding, Client: a.client}
	case "refresh_token":
		v = g.current()
		if !v.Client.authenticates(r) {
			g.refreshStatus("no_active_grant_or_client_mismatch")
			fail(w, 400, "invalid_grant")
			return
		}
		if !matches(p.Get("refresh_token"), v.RefreshHash) {
			g.refreshStatus("refresh_token_mismatch")
			fail(w, 400, "invalid_grant")
			return
		}
		// Google persistent linking: a lost response must not strand a
		// confidential client. Keep rotation for unauthenticated public clients.
		if v.Client.Method == "client_secret_post" || v.Client.Method == "client_secret_basic" {
			refresh = p.Get("refresh_token")
		}
	default:
		fail(w, 400, "unsupported_grant_type")
		return
	}
	access := rand.Text() + rand.Text()
	if refresh == "" {
		refresh = rand.Text() + rand.Text()
	}
	v.AccessHash, v.RefreshHash = digest(access), digest(refresh)
	v.AccessUntil, v.RefreshUntil = time.Now().Add(accessTTL), time.Now().Add(refreshTTL)
	if err := save(g.dir, "grant.json", v); err != nil {
		if p.Get("grant_type") == "refresh_token" {
			g.refreshStatus("save_failed")
		}
		fail(w, 500, "server_error")
		return
	}
	if p.Get("grant_type") == "refresh_token" {
		g.refreshStatus("refreshed")
	}
	respond(w, 200, map[string]any{"access_token": access, "refresh_token": refresh, "token_type": "Bearer", "expires_in": int(accessTTL.Seconds()), "scope": "mcp"})
}
