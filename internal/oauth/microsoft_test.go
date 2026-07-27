package oauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestEmailFromIDTokenPrefersSignInUsername(t *testing.T) {
	token := unsignedIDToken(t, map[string]any{
		"email":              "contact@example.com",
		"preferred_username": "mailbox@outlook.com",
	})
	if got, want := emailFromIDToken(token), "mailbox@outlook.com"; got != want {
		t.Fatalf("emailFromIDToken() = %q, want %q", got, want)
	}
}

func TestEmailFromIDTokenFallsBackToEmail(t *testing.T) {
	token := unsignedIDToken(t, map[string]any{"email": "mailbox@outlook.com"})
	if got, want := emailFromIDToken(token), "mailbox@outlook.com"; got != want {
		t.Fatalf("emailFromIDToken() = %q, want %q", got, want)
	}
}

func TestRefreshPreservesAuthorizedEmailWithoutIDToken(t *testing.T) {
	client := &Client{
		ClientID: "client-id",
		TokenURL: "https://login.example/token",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body: io.NopCloser(strings.NewReader(
					`{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`,
				)),
				Request: req,
			}, nil
		})},
	}

	refreshed, err := client.Refresh(context.Background(), Credential{
		AccessToken: "old-access", RefreshToken: "old-refresh",
		ExpiresAt: time.Now().Add(-time.Minute), Email: "mailbox@outlook.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := refreshed.Email, "mailbox@outlook.com"; got != want {
		t.Fatalf("refreshed email = %q, want %q", got, want)
	}
}

func unsignedIDToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return "header." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}
