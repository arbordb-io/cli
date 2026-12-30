package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
	"github.com/zalando/go-keyring"
)

const redacted = "[hidden]"

// Secret is a value that prints as [hidden]. Convert it to a string only to send or save it.
type Secret string

func (Secret) String() string   { return redacted }
func (Secret) GoString() string { return redacted }

// Session is a sign-in: a short-lived token for the console and the one that renews it.
type Session struct {
	AccessToken  Secret `json:"access_token,omitempty"`
	RefreshToken Secret `json:"refresh_token"`
}

// Store keeps one session.
type Store interface {
	// Load returns ErrSignedOut when there is none.
	Load() (Session, error)
	Save(Session) error
	Delete() error
}

// ErrSignedOut means nobody is signed in on this computer.
var ErrSignedOut = errors.New("not signed in")

// service names the keychain entry.
const service = "arbordb"

// Keychain is a Store in the system keychain, one entry per console address so a sign-in is
// only ever sent to the console it was made for.
type Keychain struct{ Account string }

// Load implements Store.
func (k Keychain) Load() (Session, error) {
	raw, err := keyring.Get(service, k.Account)
	if errors.Is(err, keyring.ErrNotFound) {
		return Session{}, ErrSignedOut
	}
	if err != nil {
		return Session{}, fmt.Errorf("the system keychain can't be read: %w", err)
	}
	var s Session
	if json.Unmarshal([]byte(raw), &s) != nil || s.RefreshToken == "" {
		return Session{}, ErrSignedOut
	}
	return s, nil
}

// Save implements Store. Some keychains cap an entry's size, so a session that doesn't fit
// is saved without its access token, which the next command renews.
func (k Keychain) Save(s Session) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	err = keyring.Set(service, k.Account, string(raw))
	if errors.Is(err, keyring.ErrSetDataTooBig) && s.AccessToken != "" {
		return k.Save(Session{RefreshToken: s.RefreshToken})
	}
	if err != nil {
		return fmt.Errorf("the sign-in can't be saved in the system keychain: %w", err)
	}
	return nil
}

// Delete implements Store.
func (k Keychain) Delete() error {
	err := keyring.Delete(service, k.Account)
	if err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return fmt.Errorf("the sign-in can't be removed from the system keychain: %w", err)
	}
	return nil
}

// renewBefore is how long before its expiry an access token is renewed.
const renewBefore = 30 * time.Second

// Source hands out access tokens, renewing the saved session when it needs to.
type Source struct {
	WorkOS *WorkOS
	Store  Store
	// LockPath serializes renewals between commands running at once: each renewal ends the
	// token before it, so two at the same time would sign the person out.
	LockPath string
	Now      func() time.Time
}

// Token returns an access token that is not about to expire. A non-empty rejected is one the
// console refused, which is never returned again. ErrSignedOut and ErrRejected mean the
// person has to sign in.
func (s *Source) Token(ctx context.Context, rejected Secret) (Secret, error) {
	usable := func(sess Session) bool {
		return sess.AccessToken != "" && sess.AccessToken != rejected &&
			s.Now().Add(renewBefore).Before(expiry(sess.AccessToken))
	}
	sess, err := s.Store.Load()
	if err != nil {
		return "", err
	}
	if usable(sess) {
		return sess.AccessToken, nil
	}

	if err := os.MkdirAll(filepath.Dir(s.LockPath), 0o700); err != nil {
		return "", err
	}
	lock := flock.New(s.LockPath)
	if _, err := lock.TryLockContext(ctx, 50*time.Millisecond); err != nil {
		return "", fmt.Errorf("waiting for another arbordb command: %w", err)
	}
	defer func() { _ = lock.Unlock() }()

	// Another command may have renewed it while this one waited.
	if sess, err = s.Store.Load(); err != nil {
		return "", err
	}
	if usable(sess) {
		return sess.AccessToken, nil
	}
	next, err := s.WorkOS.Refresh(ctx, sess)
	if err != nil {
		return "", err
	}
	if err := s.Store.Save(next); err != nil {
		return "", err
	}
	return next.AccessToken, nil
}
