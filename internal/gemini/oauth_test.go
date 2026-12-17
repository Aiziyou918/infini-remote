package gemini

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	origin   = "https://mcp.example.com"
	redirect = "https://oauth-redirect.googleusercontent.com/r/test-mcp"
)

func newHandler(t *testing.T, dir, target string) http.Handler {
	t.Helper()
	h, err := Handler(origin, dir, target, "read", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func request(t *testing.T, h http.Handler, status int, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	method := "GET"
	if body != "" {
		method = "POST"
	}
	r := httptest.NewRequest(method, origin+path, strings.NewReader(body))
	r.Header.Set("Origin", origin)
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if path == "/register" {
		r.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%s expected %d, got %d", path, status, w.Code)
	}
	return w
}

func field(t *testing.T, w *httptest.ResponseRecorder, key string) string {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	value, _ := v[key].(string)
	if value == "" {
		t.Fatalf("missing %s", key)
	}
	return value
}

func TestDiscoveryAndOrigin(t *testing.T) {
	h := newHandler(t, t.TempDir(), "target")
	w := request(t, h, 401, "/mcp", "{}", "")
	if !strings.Contains(w.Header().Get("WWW-Authenticate"), origin+"/.well-known/oauth-protected-resource/mcp") {
		t.Fatal("no resource discovery")
	}
	for _, suffix := range []string{"", "/mcp"} {
		if field(t, request(t, h, 200, "/.well-known/oauth-protected-resource"+suffix, "", ""), "resource") != origin+"/mcp" {
			t.Fatal("resource mismatch")
		}
	}
	if field(t, request(t, h, 200, "/.well-known/oauth-authorization-server", "", ""), "issuer") != origin {
		t.Fatal("issuer mismatch")
	}
	for _, endpoint := range []string{"http://mcp.example.com/mcp", "https://bad.example/mcp", origin + "/mcp"} {
		r := httptest.NewRequest("POST", endpoint, nil)
		if endpoint == origin+"/mcp" {
			r.Header.Set("Origin", "https://bad.example")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatalf("accepted %s", endpoint)
		}
	}
	for _, url := range []string{"http://mcp.example.com", origin + "/mcp", origin + "?x=y", "https://foo@bar.example"} {
		if _, err := Handler(url, "", "", "", nil); err == nil {
			t.Errorf("accepted %s", url)
		}
	}
}

func TestGoogleAccountLinking(t *testing.T) {
	dir := t.TempDir()
	h := newHandler(t, dir, "project-a")
	request(t, h, 400, "/register", `{"redirect_uris":["https://oauth-redirect.googleusercontent.com.evil.invalid/r/x"]}`, "")
	reg := request(t, h, 201, "/register", `{"redirect_uris":["`+redirect+`"],"token_endpoint_auth_method":"client_secret_post"}`, "")
	id, secret := field(t, reg, "client_id"), field(t, reg, "client_secret")
	proof := strings.Repeat("x", 64)
	q := url.Values{"response_type": {"code"}, "client_id": {id}, "redirect_uri": {redirect}, "code_challenge_method": {"S256"},
		"code_challenge": {digest(proof)}, "state": {"state & test"}, "resource": {origin + "/mcp"}}
	path := "/authorize?" + q.Encode()
	request(t, h, 400, strings.Replace(path, "S256", "plain", 1), "", "")
	request(t, h, 400, strings.Replace(path, "test-mcp", "other", 1), "", "")
	request(t, h, 200, path, "", "")
	request(t, h, 403, path, "pairing_code=invalid", "")
	code, err := Pair(dir)
	if err != nil {
		t.Fatal(err)
	}
	w := request(t, h, 303, path, "pairing_code="+code, "")
	request(t, h, 403, path, "pairing_code="+code, "")
	callback, err := url.Parse(w.Header().Get("Location"))
	if err != nil || callback.Query().Get("state") != q.Get("state") || callback.Query().Get("code") == "" || !strings.HasPrefix(callback.String(), redirect+"?") {
		t.Fatal("bad redirect")
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {callback.Query().Get("code")}, "redirect_uri": {redirect}, "client_id": {id}, "client_secret": {secret}, "code_verifier": {proof}}
	request(t, h, 400, "/token", form.Encode()+"&resource=bad", "")
	request(t, h, 400, "/token", strings.Replace(form.Encode(), proof, strings.Repeat("a", 64), 1), "")
	request(t, h, 400, "/token", strings.Replace(form.Encode(), secret, "wrong", 1), "")
	tokens := request(t, h, 200, "/token", form.Encode(), "")
	request(t, h, 400, "/token", form.Encode(), "")
	token, refresh := field(t, tokens, "access_token"), field(t, tokens, "refresh_token")
	request(t, h, 204, "/mcp", "{}", token)
	request(t, h, 401, "/mcp", "{}", refresh)
	request(t, newHandler(t, dir, "project-b"), 401, "/mcp", "{}", token)
	b, err := os.ReadFile(filepath.Join(dir, "grant.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{token, refresh, secret, code, proof} {
		if strings.Contains(string(b), s) {
			t.Fatal("plaintext secret stored")
		}
	}
	h = newHandler(t, dir, "project-a")
	request(t, h, 204, "/mcp", "{}", token)
	// Deploying additional tools must not expand an existing access or refresh token.
	full := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("old grant reached full access") })
	limited := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	h, err = Handler(origin, dir, "project-a", "full", full, PriorAccess{Permissions: "read", Handler: limited})
	if err != nil {
		t.Fatal(err)
	}
	request(t, h, 204, "/mcp", "{}", token)
	rf := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {id}, "client_secret": {secret}}
	next := request(t, h, 200, "/token", rf.Encode(), "")
	if field(t, next, "refresh_token") != refresh {
		t.Fatal("confidential client lost its refresh token")
	}
	request(t, h, 401, "/mcp", "{}", token)
	request(t, h, 204, "/mcp", "{}", field(t, next, "access_token"))
	// Simulate a lost response, then retry with the same refresh token.
	retry := request(t, h, 200, "/token", rf.Encode(), "")
	if field(t, retry, "refresh_token") != refresh || field(t, retry, "access_token") == field(t, next, "access_token") {
		t.Fatal("persistent retry must only replace the access token")
	}
	request(t, h, 204, "/mcp", "{}", field(t, retry, "access_token"))
	rf.Set("token", field(t, next, "refresh_token"))
	request(t, h, 200, "/revoke", rf.Encode(), "")
	request(t, h, 401, "/mcp", "{}", field(t, retry, "access_token"))
	request(t, h, 400, "/token", rf.Encode(), "")
}

func TestRefreshAfterExpiryAndRestart(t *testing.T) {
	for _, method := range []string{"client_secret_post", "none"} {
		t.Run(method, func(t *testing.T) {
			dir := t.TempDir()
			v := grant{
				Binding:    digest(origin + "\x00target\x00read"),
				Client:     client{ID: "client", Method: method, SecretHash: digest("test-password")},
				AccessHash: digest("expired-access"), AccessUntil: time.Now().Add(-time.Hour),
				RefreshHash: digest("test-refresh"), RefreshUntil: time.Now().Add(time.Hour),
			}
			if err := save(dir, "grant.json", v); err != nil {
				t.Fatal(err)
			}
			h := newHandler(t, dir, "target")
			expired := request(t, h, 401, "/mcp", "{}", "expired-access")
			if !strings.Contains(expired.Header().Get("WWW-Authenticate"), `error="invalid_token"`) {
				t.Fatal("missing expired bearer challenge")
			}
			form := url.Values{"client_id": {"client"}, "grant_type": {"refresh_token"}, "refresh_token": {"test-refresh"}}
			if method != "none" {
				request(t, h, 400, "/token", form.Encode(), "")
				form.Set("client_secret", "test-password")
			}
			reply := request(t, h, 200, "/token", form.Encode(), "")
			h = newHandler(t, dir, "target")
			request(t, h, 204, "/mcp", "{}", field(t, reply, "access_token"))
			if method == "none" {
				request(t, h, 400, "/token", form.Encode(), "")
			} else {
				request(t, h, 200, "/token", form.Encode(), "")
			}
			var stored grant
			b, err := os.ReadFile(filepath.Join(dir, "grant.json"))
			if err != nil || json.Unmarshal(b, &stored) != nil || !stored.RefreshUntil.After(v.RefreshUntil) {
				t.Fatal("refresh deadline did not slide")
			}
			log, err := os.ReadFile(filepath.Join(dir, "refresh-status.json"))
			if err != nil || strings.Contains(string(log), "test-") || strings.Contains(string(log), field(t, reply, "access_token")) {
				t.Fatal("diagnostic missing or contains credentials")
			}
		})
	}
}

func TestPairExpiresAndRevoke(t *testing.T) {
	dir := t.TempDir()
	g := gateway{dir: dir}
	code, err := Pair(dir)
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(-pairingTTL - time.Minute)
	if err := os.Chtimes(filepath.Join(dir, "pair.json"), before, before); err != nil {
		t.Fatal(err)
	}
	if g.consume(code) {
		t.Fatal("expired pairing code accepted")
	}
	code, err = Pair(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := Revoke(dir); err != nil {
		t.Fatal(err)
	}
	if g.consume(code) {
		t.Fatal("revoked code accepted")
	}
}
