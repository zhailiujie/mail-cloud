package oauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	deviceCodeEndpoint = "https://login.microsoftonline.com/common/oauth2/v2.0/devicecode"
	tokenEndpoint      = "https://login.microsoftonline.com/common/oauth2/v2.0/token"
	// openid/profile/email make the token endpoint return an id_token, which
	// identifies the mailbox that was actually authorized in the browser.
	microsoftScopes = "openid profile email offline_access https://outlook.office.com/IMAP.AccessAsUser.All"
	// Refresh keeps the pre-existing scope set so credentials issued before
	// the OIDC scopes were added keep refreshing without re-consent.
	microsoftRefreshScopes = "offline_access https://outlook.office.com/IMAP.AccessAsUser.All"
)

var (
	ErrAuthorizationPending    = errors.New("authorization pending")
	ErrSlowDown                = errors.New("authorization polling too quickly")
	ErrAuthorizationDenied     = errors.New("authorization denied")
	ErrDeviceCodeExpired       = errors.New("device code expired")
	ErrReauthorizationRequired = errors.New("microsoft OAuth reauthorization required")
)

// Credential is the encrypted-at-rest OAuth material stored for an account.
type Credential struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	TokenType    string    `json:"token_type"`
	ExpiresAt    time.Time `json:"expires_at"`
	// Email is the account address extracted from the id_token, when present.
	// Empty for credentials issued before the OIDC scopes were requested.
	Email string `json:"email,omitempty"`
}

// DeviceAuthorization is returned when a Microsoft device flow starts.
type DeviceAuthorization struct {
	DeviceCode              string
	UserCode                string
	VerificationURI         string
	VerificationURIComplete string
	Message                 string
	ExpiresIn               time.Duration
	Interval                time.Duration
}

// Client implements the Microsoft consumer OAuth2 device and refresh flows.
type Client struct {
	ClientID   string
	HTTPClient *http.Client
	DeviceURL  string
	TokenURL   string
}

func NewMicrosoftClient(clientID string) *Client {
	return &Client{
		ClientID: strings.TrimSpace(clientID),
		HTTPClient: &http.Client{
			Timeout: 20 * time.Second,
		},
		DeviceURL: deviceCodeEndpoint,
		TokenURL:  tokenEndpoint,
	}
}

func (c *Client) StartDeviceAuthorization(ctx context.Context) (*DeviceAuthorization, error) {
	if c == nil || c.ClientID == "" {
		return nil, errors.New("microsoft_client_id is empty")
	}
	values := url.Values{
		"client_id": {c.ClientID},
		"scope":     {microsoftScopes},
	}
	var response struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		Message                 string `json:"message"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
	}
	if err := c.postForm(ctx, c.DeviceURL, values, &response); err != nil {
		return nil, err
	}
	if response.DeviceCode == "" || response.UserCode == "" || response.VerificationURI == "" {
		return nil, errors.New("microsoft device authorization returned incomplete data")
	}
	if response.Interval < 1 {
		response.Interval = 5
	}
	return &DeviceAuthorization{
		DeviceCode: response.DeviceCode, UserCode: response.UserCode,
		VerificationURI:         response.VerificationURI,
		VerificationURIComplete: response.VerificationURIComplete,
		Message:                 response.Message,
		ExpiresIn:               time.Duration(response.ExpiresIn) * time.Second,
		Interval:                time.Duration(response.Interval) * time.Second,
	}, nil
}

// PollDeviceToken performs one token request. Callers enforce the interval.
func (c *Client) PollDeviceToken(ctx context.Context, deviceCode string) (*Credential, error) {
	values := url.Values{
		"client_id":   {c.ClientID},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		"device_code": {deviceCode},
	}
	return c.requestToken(ctx, values, "")
}

func (c *Client) Refresh(ctx context.Context, credential Credential) (*Credential, error) {
	if c == nil || c.ClientID == "" {
		return nil, errors.New("microsoft_client_id is empty")
	}
	if credential.RefreshToken == "" {
		return nil, errors.New("microsoft refresh token is empty")
	}
	values := url.Values{
		"client_id":     {c.ClientID},
		"grant_type":    {"refresh_token"},
		"refresh_token": {credential.RefreshToken},
		"scope":         {microsoftRefreshScopes},
	}
	refreshed, err := c.requestToken(ctx, values, credential.RefreshToken)
	if err != nil {
		return nil, err
	}
	// Refresh responses generally omit id_token because the refresh request
	// intentionally uses only the Outlook scope for compatibility with older
	// grants. Keep the identity established by the original device flow instead
	// of silently erasing it on the first token refresh.
	if refreshed.Email == "" {
		refreshed.Email = credential.Email
	}
	return refreshed, nil
}

// RefreshIfNeeded refreshes tokens that expire within five minutes.
func (c *Client) RefreshIfNeeded(ctx context.Context, credential Credential) (Credential, bool, error) {
	if credential.AccessToken != "" && time.Until(credential.ExpiresAt) > 5*time.Minute {
		return credential, false, nil
	}
	refreshed, err := c.Refresh(ctx, credential)
	if err != nil {
		return Credential{}, false, err
	}
	return *refreshed, true, nil
}

func EncodeCredential(credential Credential) ([]byte, error) {
	if credential.AccessToken == "" || credential.RefreshToken == "" {
		return nil, errors.New("incomplete microsoft OAuth credential")
	}
	return json.Marshal(credential)
}

func DecodeCredential(data []byte) (Credential, error) {
	var credential Credential
	if err := json.Unmarshal(data, &credential); err != nil {
		return credential, fmt.Errorf("decode microsoft OAuth credential: %w", err)
	}
	if credential.AccessToken == "" || credential.RefreshToken == "" {
		return credential, errors.New("incomplete microsoft OAuth credential")
	}
	return credential, nil
}

func (c *Client) requestToken(ctx context.Context, values url.Values, previousRefreshToken string) (*Credential, error) {
	if c == nil || c.ClientID == "" {
		return nil, errors.New("microsoft_client_id is empty")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenURL, strings.NewReader(values.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("microsoft token request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parseOAuthError(body, resp.StatusCode)
	}
	var token struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
		IDToken      string `json:"id_token"`
	}
	if err := json.Unmarshal(body, &token); err != nil {
		return nil, fmt.Errorf("decode microsoft token: %w", err)
	}
	if token.RefreshToken == "" {
		token.RefreshToken = previousRefreshToken
	}
	if token.AccessToken == "" || token.RefreshToken == "" {
		return nil, errors.New("microsoft token response is incomplete")
	}
	if token.ExpiresIn <= 0 {
		return nil, errors.New("microsoft token response has invalid expires_in")
	}
	if token.TokenType == "" {
		token.TokenType = "Bearer"
	}
	return &Credential{
		AccessToken: token.AccessToken, RefreshToken: token.RefreshToken,
		TokenType: token.TokenType, ExpiresAt: time.Now().UTC().Add(time.Duration(token.ExpiresIn) * time.Second),
		Email: emailFromIDToken(token.IDToken),
	}, nil
}

// emailFromIDToken extracts the authorized account's address from an id_token
// without signature verification: the token arrived over TLS directly from the
// Microsoft token endpoint and is only used to warn about account mismatches.
func emailFromIDToken(idToken string) string {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Email             string `json:"email"`
		PreferredUsername string `json:"preferred_username"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	// preferred_username is Microsoft's sign-in identifier and is the value
	// suitable for XOAUTH2's user= field. The email claim is mutable and may be
	// a contact address or alias that Outlook IMAP does not accept as the
	// mailbox login, resulting in "User is authenticated but not connected".
	if username := strings.TrimSpace(claims.PreferredUsername); username != "" {
		return username
	}
	return strings.TrimSpace(claims.Email)
}

func (c *Client) postForm(ctx context.Context, endpoint string, values url.Values, target any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(values.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("microsoft OAuth request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseOAuthError(body, resp.StatusCode)
	}
	if err := json.Unmarshal(body, target); err != nil {
		return fmt.Errorf("decode microsoft OAuth response: %w", err)
	}
	return nil
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

func parseOAuthError(body []byte, status int) error {
	var response struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	_ = json.Unmarshal(body, &response)
	switch response.Error {
	case "authorization_pending":
		return ErrAuthorizationPending
	case "slow_down":
		return ErrSlowDown
	case "authorization_declined", "access_denied":
		return ErrAuthorizationDenied
	case "expired_token", "bad_verification_code":
		return ErrDeviceCodeExpired
	case "invalid_grant", "interaction_required", "consent_required":
		description := strings.TrimSpace(response.ErrorDescription)
		if description == "" {
			description = response.Error
		}
		return fmt.Errorf("%w: %s", ErrReauthorizationRequired, description)
	}
	description := strings.TrimSpace(response.ErrorDescription)
	if description == "" {
		description = strings.TrimSpace(response.Error)
	}
	if description == "" {
		description = fmt.Sprintf("HTTP %d", status)
	}
	return fmt.Errorf("microsoft OAuth: %s", description)
}
