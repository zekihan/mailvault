package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type memoryStore map[string]string

type synchronizedBuffer struct {
	mu    sync.Mutex
	value strings.Builder
}

func (b *synchronizedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.value.Write(p)
}
func (b *synchronizedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.value.String()
}

func (s memoryStore) Get(_ context.Context, key string) (string, error) { return s[key], nil }
func (s memoryStore) Set(_ context.Context, key, value string) error    { s[key] = value; return nil }

type trackingStore struct{ gets int }

func (s *trackingStore) Get(context.Context, string) (string, error) { s.gets++; return "", nil }
func (*trackingStore) Set(context.Context, string, string) error     { return nil }

type blockingStore struct {
	entered chan struct{}
	release chan struct{}
	state   string
	once    sync.Once
}

func (s *blockingStore) Get(ctx context.Context, _ string) (string, error) {
	s.once.Do(func() { close(s.entered) })
	select {
	case <-s.release:
		return s.state, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (*blockingStore) Set(context.Context, string, string) error { return nil }

func TestXOAUTH2WirePayload(t *testing.T) {
	_, response, err := NewXOAUTH2("user@example.com", "synthetic-token").Start()
	if err != nil {
		t.Fatal(err)
	}
	const want = "user=user@example.com\x01auth=Bearer synthetic-token\x01\x01"
	if string(response) != want {
		t.Fatalf("payload = %q, want %q", response, want)
	}
	if got := base64.StdEncoding.EncodeToString(response); got != "dXNlcj11c2VyQGV4YW1wbGUuY29tAWF1dGg9QmVhcmVyIHN5bnRoZXRpYy10b2tlbgEB" {
		t.Fatalf("wire payload = %q", got)
	}
	continuation, err := NewXOAUTH2("user@example.com", "synthetic-token").Next([]byte(`{"status":"401"}`))
	if err != nil || continuation == nil || len(continuation) != 0 {
		t.Fatalf("challenge response = %v, %v; want empty SASL response", continuation, err)
	}
}

type deviceLoginFixture struct {
	tokenRequests, devicePolls int
}

func (fixture *deviceLoginFixture) handle(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/devicecode") {
			fixture.handleDeviceCode(t, w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/token") {
			fixture.handleToken(t, w, r)
			return
		}
		http.NotFound(w, r)
	})
}

func (fixture *deviceLoginFixture) handleDeviceCode(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	if r.Form.Get("scope") == "" || r.Form.Get("client_id") != "synthetic-client" {
		t.Errorf("device form missing required fields: %v", r.Form)
	}
	if err := json.NewEncoder(w).Encode(map[string]any{"device_code": "synthetic-device-code", "user_code": "ABCD-EFGH", "verification_uri": "https://example.invalid/device", "expires_in": 60, "interval": 1}); err != nil {
		t.Fatal(err)
	}
}

func (fixture *deviceLoginFixture) handleToken(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	fixture.tokenRequests++
	switch r.Form.Get("grant_type") {
	case "urn:ietf:params:oauth:grant-type:device_code":
		fixture.handleDevicePoll(t, w)
	case "refresh_token":
		fixture.handleRefresh(t, w, r)
	default:
		t.Errorf("unexpected grant type %q", r.Form.Get("grant_type"))
	}
}

func (fixture *deviceLoginFixture) handleDevicePoll(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	fixture.devicePolls++
	if fixture.devicePolls == 1 {
		if err := json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"}); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := json.NewEncoder(w).Encode(map[string]any{"access_token": "synthetic-initial-access", "refresh_token": "synthetic-refresh", "expires_in": 1}); err != nil {
		t.Fatal(err)
	}
}

func (fixture *deviceLoginFixture) handleRefresh(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	if r.Form.Get("refresh_token") != "synthetic-refresh" {
		t.Errorf("refresh token = %q", r.Form.Get("refresh_token"))
	}
	if err := json.NewEncoder(w).Encode(map[string]any{"access_token": "synthetic-access", "refresh_token": "synthetic-rotated", "expires_in": 3600}); err != nil {
		t.Fatal(err)
	}
}

func runDeviceLogin(ctx context.Context, t *testing.T, cfg *Config, store memoryStore) strings.Builder {
	t.Helper()
	var instructions strings.Builder
	if err := DeviceLogin(ctx, cfg, "account-key", store, &instructions); err != nil {
		t.Fatal(err)
	}
	return instructions
}

func checkDeviceLoginSaved(t *testing.T, store memoryStore) tokenState {
	t.Helper()
	var saved tokenState
	if err := json.Unmarshal([]byte(store["account-key"]), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.RefreshToken != "synthetic-refresh" {
		t.Fatalf("saved refresh token = %q", saved.RefreshToken)
	}
	return saved
}

func expireDeviceLoginState(t *testing.T, store memoryStore, saved tokenState) {
	t.Helper()
	saved.Expiry = time.Now().Add(-time.Minute)
	encoded, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	store["account-key"] = string(encoded)
}

func TestDeviceLoginAndRefresh(t *testing.T) {
	fixture := &deviceLoginFixture{}
	server := httptest.NewServer(fixture.handle(t))
	defer server.Close()
	store := memoryStore{}
	cfg := Config{ClientID: "synthetic-client", DeviceCodeURL: server.URL + "/devicecode", TokenURL: server.URL + "/token", HTTPClient: server.Client()}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	instructions := runDeviceLogin(ctx, t, &cfg, store)
	if !strings.Contains(instructions.String(), "ABCD-EFGH") || strings.Contains(instructions.String(), "synthetic-access") {
		t.Fatalf("unexpected device instructions: %q", instructions.String())
	}
	saved := checkDeviceLoginSaved(t, store)
	expireDeviceLoginState(t, store, saved)
	provider, err := NewTokenProvider(&cfg, "account-key", store)
	if err != nil {
		t.Fatal(err)
	}
	got, err := provider.AccessToken(ctx)
	if err != nil || got != "synthetic-access" {
		t.Fatalf("AccessToken() = %q, %v", got, err)
	}
	checkDeviceLoginRotated(t, store, fixture.tokenRequests)
}

func checkDeviceLoginRotated(t *testing.T, store memoryStore, tokenRequests int) {
	t.Helper()
	var saved tokenState
	if err := json.Unmarshal([]byte(store["account-key"]), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.RefreshToken != "synthetic-rotated" || tokenRequests != 3 {
		t.Fatalf("refresh was not atomically rotated: state=%+v requests=%d", saved, tokenRequests)
	}
}

func TestOAuthErrorsDoNotLeakResponseBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, `{"error":"invalid_grant","error_description":"secret-token-value"}`)
	}))
	defer server.Close()
	rawCfg := Config{ClientID: "synthetic-client", TokenURL: server.URL + "/token", DeviceCodeURL: server.URL + "/devicecode", HTTPClient: server.Client()}
	cfg := rawCfg.normalized()
	_, err := requestToken(t.Context(), &cfg, url.Values{"grant_type": {"refresh_token"}})
	if err == nil || strings.Contains(err.Error(), "secret-token-value") {
		t.Fatalf("error exposed response body: %v", err)
	}
}

func TestCanceledTokenLookupDoesNotAccessKeyring(t *testing.T) {
	store := &trackingStore{}
	provider, err := NewTokenProvider(&Config{ClientID: "synthetic-client"}, "account", store)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := provider.AccessToken(ctx); err == nil {
		t.Fatal("canceled token lookup succeeded")
	}
	if store.gets != 0 {
		t.Fatalf("canceled lookup accessed keyring %d times", store.gets)
	}
}

func TestCanceledTokenLookupDoesNotWaitForProviderGate(t *testing.T) {
	state, err := json.Marshal(tokenState{AccessToken: "cached-access", RefreshToken: "cached-refresh", Expiry: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	store := &blockingStore{entered: make(chan struct{}), release: make(chan struct{}), state: string(state)}
	provider, err := NewTokenProvider(&Config{ClientID: "synthetic-client"}, "account", store)
	if err != nil {
		t.Fatal(err)
	}
	firstDone := make(chan error, 1)
	go func() {
		token, err := provider.AccessToken(t.Context())
		if err == nil && token != "cached-access" {
			err = fmt.Errorf("unexpected access token %q", token)
		}
		firstDone <- err
	}()
	<-store.entered
	ctx, cancel := context.WithCancel(t.Context())
	secondDone := make(chan error, 1)
	go func() { _, err := provider.AccessToken(ctx); secondDone <- err }()
	cancel()
	select {
	case err := <-secondDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("second AccessToken() = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		close(store.release)
		t.Fatal("canceled token lookup waited for provider gate")
	}
	close(store.release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
}

func writeJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Errorf("encode fixture response: %v", err)
	}
}

func TestDeviceLoginHonorsCancellation(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/devicecode") {
			close(started)
			writeJSON(t, w, map[string]any{"device_code": "synthetic-device-code", "user_code": "ABCD-EFGH", "verification_uri": "https://example.invalid/device", "expires_in": 60, "interval": 30})
			return
		}
		t.Error("token polling should not run after cancellation")
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		deviceCfg := Config{ClientID: "synthetic-client", DeviceCodeURL: server.URL + "/devicecode", TokenURL: server.URL + "/token", HTTPClient: server.Client()}
		done <- DeviceLogin(ctx, &deviceCfg, "account", memoryStore{}, &strings.Builder{})
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("DeviceLogin() = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("DeviceLogin did not stop after cancellation")
	}
}

func TestOAuthRequestsDoNotFollowRedirects(t *testing.T) {
	var downstreamCalls int
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downstreamCalls++
		_, _ = fmt.Fprint(w, `{"access_token":"should-not-be-requested","expires_in":3600}`)
	}))
	defer downstream.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, downstream.URL+"/capture", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	rawCfg := Config{ClientID: "synthetic-client", TokenURL: server.URL + "/token", DeviceCodeURL: server.URL + "/devicecode", HTTPClient: server.Client()}
	cfg := rawCfg.normalized()
	if _, err := requestToken(t.Context(), &cfg, url.Values{"grant_type": {"refresh_token"}}); err == nil {
		t.Fatal("redirect response accepted")
	}
	if downstreamCalls != 0 {
		t.Fatalf("OAuth POST followed redirect %d times", downstreamCalls)
	}
}

func TestRefreshPreservesRefreshTokenWhenRotationOmitted(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{"access_token": "synthetic-access", "expires_in": 3600})
	}))
	defer server.Close()
	store := memoryStore{}
	state, err := json.Marshal(tokenState{RefreshToken: "synthetic-refresh", Expiry: time.Now().Add(-time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	store["account"] = string(state)
	provider, err := NewTokenProvider(&Config{ClientID: "synthetic-client", TokenURL: server.URL + "/token", DeviceCodeURL: server.URL + "/devicecode", HTTPClient: server.Client()}, "account", store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.AccessToken(t.Context()); err != nil {
		t.Fatal(err)
	}
	var saved tokenState
	if err := json.Unmarshal([]byte(store["account"]), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.RefreshToken != "synthetic-refresh" || saved.AccessToken != "synthetic-access" {
		t.Fatalf("refresh token was lost: %+v", saved)
	}
}

type loopbackTokenFixture struct {
	gotVerifier string
}

func (fixture *loopbackTokenFixture) handle(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse token form: %v", err)
			return
		}
		if r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("client_id") != "google-client" || r.Form.Get("code") != "fixture-code" || r.Form.Get("redirect_uri") == "" {
			t.Errorf("unexpected token form: %v", r.Form)
		}
		fixture.gotVerifier = r.Form.Get("code_verifier")
		writeJSON(t, w, map[string]any{"access_token": "fixture-access", "refresh_token": "fixture-refresh", "expires_in": 3600})
	})
}

func waitLoopbackOutput(t *testing.T, output *synchronizedBuffer) string {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !strings.Contains(output.String(), "Open this URL") && time.Now().Before(deadline) {
		<-time.After(time.Millisecond)
	}
	lines := strings.Split(output.String(), "\n")
	if len(lines) < 2 {
		t.Fatalf("missing authorization URL: %q", output.String())
	}
	return lines[1]
}

func parseLoopbackAuthURL(t *testing.T, output *synchronizedBuffer) url.Values {
	t.Helper()
	authLine := waitLoopbackOutput(t, output)
	authURL, err := url.Parse(authLine)
	if err != nil {
		t.Fatal(err)
	}
	queryParams := authURL.Query()
	if queryParams.Get("code_challenge_method") != "S256" || queryParams.Get("state") == "" {
		t.Fatalf("authorization request missing state/PKCE: %v", queryParams)
	}
	return queryParams
}

func doLoopbackCallback(t *testing.T, queryParams url.Values, code string) {
	t.Helper()
	redirect, err := url.Parse(queryParams.Get("redirect_uri"))
	if err != nil {
		t.Fatal(err)
	}
	callbackURL := *redirect
	callbackURL.Path = ""
	callbackQuery := callbackURL.Query()
	callbackQuery.Set("state", queryParams.Get("state"))
	callbackQuery.Set("code", code)
	callbackURL.RawQuery = callbackQuery.Encode()
	request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, callbackURL.String(), http.NoBody)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
}

func TestGoogleLoopbackLoginUsesStateAndPKCE(t *testing.T) {
	fixture := &loopbackTokenFixture{}
	tokenServer := httptest.NewServer(fixture.handle(t))
	defer tokenServer.Close()
	store := memoryStore{}
	var output synchronizedBuffer
	cfg := Config{Provider: "google", ClientID: "google-client", AuthorizationURL: "https://accounts.example.invalid/auth", TokenURL: tokenServer.URL, HTTPClient: tokenServer.Client()}
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() { done <- LoopbackLogin(ctx, &cfg, "account", store, &output) }()
	queryParams := parseLoopbackAuthURL(t, &output)
	doLoopbackCallback(t, queryParams, "fixture-code")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	checkLoopbackPKCE(t, fixture.gotVerifier, queryParams, &output)
	checkLoopbackSaved(t, store)
}

func checkLoopbackPKCE(t *testing.T, gotVerifier string, queryParams url.Values, output *synchronizedBuffer) {
	t.Helper()
	challengeSum := sha256.Sum256([]byte(gotVerifier))
	if gotVerifier == "" || queryParams.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(challengeSum[:]) {
		t.Fatal("token exchange verifier did not match PKCE challenge")
	}
	if strings.Contains(output.String(), "fixture-access") || strings.Contains(output.String(), "fixture-refresh") {
		t.Fatal("OAuth output leaked tokens")
	}
}

func checkLoopbackSaved(t *testing.T, store memoryStore) {
	t.Helper()
	var saved tokenState
	if err := json.Unmarshal([]byte(store["account"]), &saved); err != nil || saved.RefreshToken != "fixture-refresh" {
		t.Fatalf("saved token state = %+v, %v", saved, err)
	}
}

func TestGoogleLoopbackRejectsStateAndHonorsCancellation(t *testing.T) {
	var output synchronizedBuffer
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- LoopbackLogin(ctx, &Config{Provider: "google", ClientID: "client"}, "account", memoryStore{}, &output)
	}()
	deadline := time.Now().Add(time.Second)
	for !strings.Contains(output.String(), "Open this URL") && time.Now().Before(deadline) {
		<-time.After(time.Millisecond)
	}
	if !strings.Contains(output.String(), "Open this URL") {
		select {
		case err := <-done:
			t.Fatalf("loopback flow did not start: %v", err)
		default:
			t.Fatal("loopback flow did not start")
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("LoopbackLogin() = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("loopback login ignored cancellation")
	}
}

func TestGoogleLoopbackRejectsMismatchedState(t *testing.T) {
	var output synchronizedBuffer
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		done <- LoopbackLogin(ctx, &Config{Provider: "google", ClientID: "client"}, "account", memoryStore{}, &output)
	}()
	deadline := time.Now().Add(time.Second)
	for !strings.Contains(output.String(), "Open this URL") && time.Now().Before(deadline) {
		<-time.After(time.Millisecond)
	}
	lines := strings.Split(output.String(), "\n")
	if len(lines) < 2 {
		t.Fatal("authorization URL was not written")
	}
	parsed, err := url.Parse(lines[1])
	if err != nil {
		t.Fatal(err)
	}
	redirect, err := url.Parse(parsed.Query().Get("redirect_uri"))
	if err != nil {
		t.Fatal(err)
	}
	callback := *redirect
	callback.Path = ""
	query := callback.Query()
	query.Set("state", "wrong-state")
	query.Set("code", "fixture-code")
	callback.RawQuery = query.Encode()
	request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, callback.String(), http.NoBody)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("mismatched state status = %d", response.StatusCode)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("LoopbackLogin() after cancel = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("loopback login did not honor cancellation after state mismatch")
	}
}
