// Package auth signs a person in through the browser and keeps that sign-in in the system
// keychain. The tool never sees a password.
package auth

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
	deviceGrant  = "urn:ietf:params:oauth:grant-type:device_code"
	refreshGrant = "refresh_token"
	maxResponse  = 1 << 20
)

// Errors that end a sign-in.
var (
	ErrDenied   = errors.New("the sign-in was declined in the browser")
	ErrExpired  = errors.New("the sign-in code expired before it was approved")
	ErrRejected = errors.New("the saved sign-in is no longer valid")
)

// WorkOS is the console's sign-in service, called as a public client: it has a client ID and
// no secret.
type WorkOS struct {
	BaseURL  string
	ClientID string
	HTTP     *http.Client
	// Sleep waits between polls; nil waits for real.
	Sleep func(context.Context, time.Duration) error
}

// Device is one sign-in waiting for the person's approval. Show UserCode and
// VerificationURL; deviceCode is a secret and never leaves this package.
type Device struct {
	UserCode        string
	VerificationURL string
	deviceCode      string
	interval        time.Duration
	expires         time.Duration
}

// Start asks for a sign-in code.
func (w *WorkOS) Start(ctx context.Context) (Device, error) {
	var out struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
		URI        string `json:"verification_uri"`
		Complete   string `json:"verification_uri_complete"`
		ExpiresIn  int    `json:"expires_in"`
		Interval   int    `json:"interval"`
	}
	code, err := w.post(ctx, "/user_management/authorize/device", url.Values{"client_id": {w.ClientID}}, &out)
	if err != nil {
		return Device{}, err
	}
	if code != "" {
		return Device{}, fmt.Errorf("starting the sign-in failed: %s", code)
	}
	d := Device{
		UserCode: out.UserCode, VerificationURL: out.Complete, deviceCode: out.DeviceCode,
		interval: time.Duration(max(out.Interval, 1)) * time.Second,
		expires:  time.Duration(out.ExpiresIn) * time.Second,
	}
	if d.VerificationURL == "" {
		d.VerificationURL = out.URI
	}
	if d.deviceCode == "" || d.UserCode == "" || !secureURL(d.VerificationURL) {
		return Device{}, errors.New("starting the sign-in failed: unexpected answer")
	}
	if d.expires <= 0 {
		d.expires = 5 * time.Minute
	}
	return d, nil
}

// Wait polls until the person approves or declines d, or it expires.
func (w *WorkOS) Wait(ctx context.Context, d Device) (Session, error) {
	interval, waited := d.interval, time.Duration(0)
	for {
		if waited += interval; waited > d.expires {
			return Session{}, ErrExpired
		}
		if err := w.sleep(ctx, interval); err != nil {
			return Session{}, err
		}
		s, code, err := w.token(ctx, url.Values{
			"grant_type": {deviceGrant}, "device_code": {d.deviceCode}, "client_id": {w.ClientID},
		})
		if err != nil {
			// A dropped connection must not lose a sign-in the person is approving.
			if ctx.Err() != nil {
				return Session{}, ctx.Err()
			}
			continue
		}
		switch code {
		case "":
			return s, nil
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
		case "access_denied":
			return Session{}, ErrDenied
		case "expired_token":
			return Session{}, ErrExpired
		default:
			return Session{}, fmt.Errorf("the sign-in failed: %s", code)
		}
	}
}

// Refresh trades s's refresh token for a new session. The old token stops working, so the
// caller must save the result. ErrRejected means the person has to sign in again.
func (w *WorkOS) Refresh(ctx context.Context, s Session) (Session, error) {
	next, code, err := w.token(ctx, url.Values{
		"grant_type": {refreshGrant}, "refresh_token": {string(s.RefreshToken)}, "client_id": {w.ClientID},
	})
	if err != nil {
		return Session{}, err
	}
	if code == "invalid_grant" {
		return Session{}, ErrRejected
	}
	if code != "" {
		return Session{}, fmt.Errorf("renewing the sign-in failed: %s", code)
	}
	return next, nil
}

func (w *WorkOS) token(ctx context.Context, form url.Values) (Session, string, error) {
	var out struct {
		Access  Secret `json:"access_token"`
		Refresh Secret `json:"refresh_token"`
	}
	code, err := w.post(ctx, "/user_management/authenticate", form, &out)
	if err != nil || code != "" {
		return Session{}, code, err
	}
	if out.Access == "" || out.Refresh == "" {
		return Session{}, "", errors.New("the sign-in service sent an incomplete answer")
	}
	return Session{AccessToken: out.Access, RefreshToken: out.Refresh}, "", nil
}

// post sends form and decodes a success into out, or returns the service's error code. A
// server failure is an error, so it is never mistaken for a refusal.
func (w *WorkOS) post(ctx context.Context, path string, form url.Values, out any) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.BaseURL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := w.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("the sign-in service can't be reached: %w", err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxResponse))
	if err != nil {
		return "", fmt.Errorf("the sign-in service can't be reached: %w", err)
	}
	if res.StatusCode/100 == 2 {
		if err := json.Unmarshal(body, out); err != nil {
			return "", errors.New("the sign-in service sent an unreadable answer")
		}
		return "", nil
	}
	var refusal struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	_ = json.Unmarshal(body, &refusal)
	if refusal.Error == "" {
		refusal.Error = refusal.Code
	}
	if res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests || refusal.Error == "" {
		return "", fmt.Errorf("the sign-in service answered HTTP %d", res.StatusCode)
	}
	return refusal.Error, nil
}

func (w *WorkOS) sleep(ctx context.Context, d time.Duration) error {
	if w.Sleep != nil {
		return w.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// secureURL reports whether raw is an https address, or an http one on this computer.
func secureURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && Loopback(u.Hostname())
}

// Loopback reports whether host is this computer.
func Loopback(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// expiry reads a token's own expiry without checking its signature, which is the console's
// job; the zero time means unknown.
func expiry(token Secret) time.Time {
	parts := strings.Split(string(token), ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(raw, &claims) != nil || claims.Exp == 0 {
		return time.Time{}
	}
	return time.Unix(claims.Exp, 0)
}
