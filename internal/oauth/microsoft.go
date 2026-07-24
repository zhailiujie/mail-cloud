package oauth

import (
	"context"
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
	deviceCodeEndpoint = "https://login.microsoftonline.com/consumers/oauth2/v2.0/devicecode"
	tokenEndpoint      = "https://login.microsoftonline.com/consumers/oauth2/v2.0/token"
	microsoftScopes    = "offline_access https://outlook.office.com/IMAP.AccessAsUser.All"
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
		"scope":         {microsoftScopes},
	}
	return c.requestToken(ctx, values, credential.RefreshToken)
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
	}, nil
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
