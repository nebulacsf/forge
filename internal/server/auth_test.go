package server

import (
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"forge/internal/config"
)

// authApp builds a server whose configuration has the given admin password and
// returns a client with a cookie jar plus a raw client without one, so a test
// can tell "the gate is open" from "this browser is authenticated".
func authApp(t *testing.T, password string) (*httptest.Server, *http.Client, *http.Client) {
	t.Helper()
	cfg, st, _ := modelsFixture(t)
	setPassword(t, cfg, password)
	app := httptest.NewServer(New(cfg, st, os.DirFS("."), "test").Handler())
	t.Cleanup(app.Close)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return app, &http.Client{Jar: jar}, &http.Client{}
}

// setPassword stores an admin password through the real configuration path so
// validate() runs exactly as it would from the Settings dialog.
func setPassword(t *testing.T, cfg *config.Manager, password string) {
	t.Helper()
	next := cfg.Get()
	next.Server.AdminPassword = password
	if err := cfg.Update(next); err != nil {
		t.Fatalf("update config with password %q: %v", password, err)
	}
}

func doJSON(t *testing.T, client *http.Client, method, url, body string) (*http.Response, map[string]any) {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var payload map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	return resp, payload
}

func login(t *testing.T, client *http.Client, base, password string) *http.Response {
	t.Helper()
	resp, _ := doJSON(t, client, http.MethodPost, base+"/api/auth/login",
		`{"password":"`+password+`"}`)
	return resp
}

// TestAuthGateStaysOffWithoutPassword pins the backwards-compatible case: with
// no admin_password configured the API behaves exactly as before the login
// existed, which is what keeps a loopback-only install frictionless.
func TestAuthGateStaysOffWithoutPassword(t *testing.T) {
	app, anon, _ := authApp(t, "")

	resp, _ := doJSON(t, anon, http.MethodGet, app.URL+"/api/projects", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/projects = %d, want 200 when no password is set", resp.StatusCode)
	}

	resp, payload := doJSON(t, anon, http.MethodGet, app.URL+"/api/auth/me", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/auth/me = %d, want 200", resp.StatusCode)
	}
	// With no gate there is nothing to authenticate, so the UI must not render
	// a login screen nobody can get past.
	if payload["required"] != false || payload["authenticated"] != true {
		t.Fatalf("auth/me = %v, want required=false authenticated=true", payload)
	}
}

// TestAuthGateRejectsAnonymousRequests is the core regression test for the
// exposed-instance risk: every gated route must answer 401 until a cookie
// proves the caller knows the password.
func TestAuthGateRejectsAnonymousRequests(t *testing.T) {
	app, _, anon := authApp(t, "hunter2-secret")

	// Health and the auth endpoints stay public so a probe and the login screen
	// itself keep working without a session.
	for _, path := range []string{"/api/health", "/api/auth/me"} {
		resp, _ := doJSON(t, anon, http.MethodGet, app.URL+path, "")
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s = %d, want 200 (public)", path, resp.StatusCode)
		}
	}

	// These are the endpoints that leaked the provider API keys to the LAN.
	for _, path := range []string{"/api/config", "/api/providers", "/api/projects", "/api/models"} {
		resp, payload := doJSON(t, anon, http.MethodGet, app.URL+path, "")
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET %s = %d, want 401", path, resp.StatusCode)
		}
		if payload["auth"] != "required" {
			t.Errorf("GET %s payload = %v, want auth=required so the UI can open the gate", path, payload)
		}
	}

	// The embedded assets must keep loading, because they are the login screen.
	resp, err := anon.Get(app.URL + "/index.html")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /index.html = %d, want 200 (static assets are public)", resp.StatusCode)
	}
}

func TestLoginIssuesSessionCookieAndGrantsAccess(t *testing.T) {
	app, client, anon := authApp(t, "hunter2-secret")

	resp, _ := doJSON(t, anon, http.MethodGet, app.URL+"/api/auth/me", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("auth/me = %d", resp.StatusCode)
	}

	loginResp := login(t, client, app.URL, "hunter2-secret")
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d, want 200", loginResp.StatusCode)
	}
	cookies := loginResp.Cookies()
	if len(cookies) != 1 {
		t.Fatalf("login set %d cookies, want 1", len(cookies))
	}
	cookie := cookies[0]
	if cookie.Name != authCookieName || cookie.Value == "" {
		t.Fatalf("cookie = %q, want a non-empty %s", cookie.Name, authCookieName)
	}
	if !cookie.HttpOnly {
		t.Error("session cookie must be HttpOnly so page scripts cannot read it")
	}
	if cookie.SameSite != http.SameSiteLaxMode {
		t.Errorf("SameSite = %v, want Lax (CSRF cover)", cookie.SameSite)
	}
	if cookie.Path != "/" {
		t.Errorf("Path = %q, want /", cookie.Path)
	}

	// With the cookie the very endpoints that rejected the anonymous client open.
	for _, path := range []string{"/api/projects", "/api/config"} {
		resp, _ := doJSON(t, client, http.MethodGet, app.URL+path, "")
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s with a valid cookie = %d, want 200", path, resp.StatusCode)
		}
	}
}

func TestLoginRejectsWrongPassword(t *testing.T) {
	app, client, _ := authApp(t, "hunter2-secret")

	resp := login(t, client, app.URL, "wrong-password")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("login with a wrong password = %d, want 401", resp.StatusCode)
	}
	resp, _ = doJSON(t, client, http.MethodGet, app.URL+"/api/projects", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("gated route after a failed login = %d, want 401", resp.StatusCode)
	}
}

// TestLoginLimiterBlocksRepeatedFailures covers the brute-force guard: without
// it, exposing Forge on a LAN turns the single password into a guessing game.
func TestLoginLimiterBlocksRepeatedFailures(t *testing.T) {
	app, client, _ := authApp(t, "hunter2-secret")

	for i := 0; i < loginMaxAttempts; i++ {
		if resp := login(t, client, app.URL, "wrong-password"); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d = %d, want 401", i+1, resp.StatusCode)
		}
	}
	// Even the right password is refused while the address is blocked.
	resp := login(t, client, app.URL, "hunter2-secret")
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("login while blocked = %d, want 429", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Error("a blocked login must advertise Retry-After")
	}
}

// TestCookieIsBoundToThePassword proves the stateless design: rotating the
// password invalidates every outstanding cookie with no stored session list.
func TestCookieIsBoundToThePassword(t *testing.T) {
	cfg, st, _ := modelsFixture(t)
	setPassword(t, cfg, "hunter2-secret")
	app := httptest.NewServer(New(cfg, st, os.DirFS("."), "test").Handler())
	defer app.Close()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	if resp := login(t, client, app.URL, "hunter2-secret"); resp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d", resp.StatusCode)
	}

	setPassword(t, cfg, "another-secret")

	resp, _ := doJSON(t, client, http.MethodGet, app.URL+"/api/projects", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a cookie signed with the old password = %d, want 401", resp.StatusCode)
	}
}

func TestLogoutClearsTheSession(t *testing.T) {
	app, client, _ := authApp(t, "hunter2-secret")
	if resp := login(t, client, app.URL, "hunter2-secret"); resp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d", resp.StatusCode)
	}
	resp, _ := doJSON(t, client, http.MethodPost, app.URL+"/api/auth/logout", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("logout = %d, want 200", resp.StatusCode)
	}
	resp, _ = doJSON(t, client, http.MethodGet, app.URL+"/api/projects", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("gated route after logout = %d, want 401", resp.StatusCode)
	}
}

// TestPublicConfigMasksAdminPassword keeps the secret out of the API payload,
// which is the same contract the provider API key already follows.
func TestPublicConfigMasksAdminPassword(t *testing.T) {
	cfg, st, _ := modelsFixture(t)
	setPassword(t, cfg, "hunter2-secret")
	app := httptest.NewServer(New(cfg, st, os.DirFS("."), "test").Handler())
	defer app.Close()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	if resp := login(t, client, app.URL, "hunter2-secret"); resp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d", resp.StatusCode)
	}

	resp, payload := doJSON(t, client, http.MethodGet, app.URL+"/api/config", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/config = %d", resp.StatusCode)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "hunter2-secret") {
		t.Fatal("GET /api/config leaked the admin password")
	}
	if payload["password_set"] != true || payload["auth_required"] != true {
		t.Fatalf("payload = %v, want password_set and auth_required true", payload)
	}
	serverCfg, _ := payload["config"].(map[string]any)["server"].(map[string]any)
	if got := serverCfg["admin_password"]; got == "" {
		t.Fatal("admin_password should come back masked, not empty: the UI must be able to tell it is set")
	}
}
