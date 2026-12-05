package omada

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap/zaptest"
)

func tokenReply(access, refresh string) []byte {
	b, _ := json.Marshal(authorizeTokenResponse{Result: authToken{AccessToken: access, RefreshToken: refresh, ExpiresInSecs: 7200}})
	return b
}

func newTestAuthClient(t *testing.T, url string) *authClient {
	t.Helper()
	return &authClient{
		logger:       zaptest.NewLogger(t),
		httpClient:   http.DefaultClient,
		url:          url,
		clientID:     "my-client-id",
		clientSecret: "s3cret&=value", // exercises query escaping
		omadaCID:     "my-cid",
	}
}

// An expired access token must be refreshed by a request that is shaped the
// way Omada documents it, to the controller's own URL.
func TestRefreshTokenRequestShape(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if r.Method != http.MethodPost || r.URL.Path != "/openapi/authorize/token" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		for k, want := range map[string]string{
			"client_id":     "my-client-id",
			"client_secret": "s3cret&=value",
			"refresh_token": "old-refresh",
			"grant_type":    "refresh_token",
		} {
			if got := q.Get(k); got != want {
				t.Errorf("query %s = %q, want %q", k, got, want)
			}
		}
		w.Write(tokenReply("new-access", "new-refresh"))
	}))
	defer srv.Close()

	c := newTestAuthClient(t, srv.URL)
	c.token = &authToken{AccessToken: "old-access", RefreshToken: "old-refresh"}
	c.accessTokenExpiresAt = time.Now().Add(-time.Minute)

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/anything", nil)
	if err := c.addBearerTokenToAPIRequest(context.Background(), req); err != nil {
		t.Fatalf("addBearerTokenToAPIRequest: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("token endpoint called %d times, want 1", calls.Load())
	}
	if got := req.Header.Get("Authorization"); got != "AccessToken=new-access" {
		t.Errorf("Authorization = %q, want the refreshed token", got)
	}
	if c.token.RefreshToken != "new-refresh" {
		t.Errorf("refresh token not updated: %q", c.token.RefreshToken)
	}
}

// A still-valid access token must not trigger any token request.
func TestValidTokenNotRefreshed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected token request %s", r.URL)
	}))
	defer srv.Close()

	c := newTestAuthClient(t, srv.URL)
	c.token = &authToken{AccessToken: "ok", RefreshToken: "r"}
	c.accessTokenExpiresAt = time.Now().Add(time.Hour)

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/anything", nil)
	if err := c.addBearerTokenToAPIRequest(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("Authorization"); got != "AccessToken=ok" {
		t.Errorf("Authorization = %q", got)
	}
}

// An expired refresh token (-44114) falls back to a fresh client-credentials
// grant.
func TestRefreshTokenExpiredFallsBackToObtain(t *testing.T) {
	var refreshCalls, obtainCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("grant_type") == "refresh_token" {
			refreshCalls.Add(1)
			b, _ := json.Marshal(authorizeTokenResponse{ErrorCode: -44114, Message: "refresh token expired"})
			w.Write(b)
			return
		}
		obtainCalls.Add(1)
		w.Write(tokenReply("fresh-access", "fresh-refresh"))
	}))
	defer srv.Close()

	c := newTestAuthClient(t, srv.URL)
	c.token = &authToken{AccessToken: "old", RefreshToken: "dead"}
	c.accessTokenExpiresAt = time.Now().Add(-time.Minute)

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/anything", nil)
	if err := c.addBearerTokenToAPIRequest(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if refreshCalls.Load() != 1 || obtainCalls.Load() != 1 {
		t.Errorf("refresh=%d obtain=%d, want 1 and 1", refreshCalls.Load(), obtainCalls.Load())
	}
	if got := req.Header.Get("Authorization"); got != "AccessToken=fresh-access" {
		t.Errorf("Authorization = %q", got)
	}
}

// An Omada error response (other than the handled expired-refresh-token code)
// must surface as an error, not be treated as a successful refresh/obtain.
func TestTokenAPIErrorsAreReturned(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := json.Marshal(authorizeTokenResponse{ErrorCode: -44112, Message: "bad credentials"})
		w.Write(b)
	}))
	defer srv.Close()

	t.Run("obtain", func(t *testing.T) {
		c := newTestAuthClient(t, srv.URL)
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/anything", nil)
		if err := c.addBearerTokenToAPIRequest(context.Background(), req); err == nil {
			t.Fatal("expected an error obtaining a token, got nil")
		}
		if got := req.Header.Get("Authorization"); got != "" {
			t.Errorf("Authorization = %q, want none", got)
		}
	})
	t.Run("refresh", func(t *testing.T) {
		c := newTestAuthClient(t, srv.URL)
		c.token = &authToken{AccessToken: "old", RefreshToken: "r"}
		c.accessTokenExpiresAt = time.Now().Add(-time.Minute)
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/anything", nil)
		if err := c.addBearerTokenToAPIRequest(context.Background(), req); err == nil {
			t.Fatal("expected an error refreshing a token, got nil")
		}
	})
}
