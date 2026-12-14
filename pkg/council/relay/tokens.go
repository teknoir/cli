package relay

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// TokenPrefix identifies relay task tokens issued for a live Coder task.
const TokenPrefix = "tbt_"

// MaxLiveTokens caps how many task tokens may be active concurrently in memory.
const MaxLiveTokens = 4

// ErrTooManyTokens is returned when MaxLiveTokens non-expired tokens are already live.
var ErrTooManyTokens = errors.New("relay: too many live task tokens")

// TaskGrant binds a short-lived task token to one live council turn and member.
type TaskGrant struct {
	Turn     string
	Claim    string
	Member   string
	Deadline time.Time
}

type tokenEntry struct {
	token   string
	grant   TaskGrant
	revoked chan struct{}
}

// TokenStore holds active task tokens in memory only. Tokens are never written to disk or logged.
type TokenStore struct {
	mu      sync.Mutex
	maxLive int
	now     func() time.Time
	entries []tokenEntry
}

// NewTokenStore creates an in-memory TokenStore. A zero maxLive defaults to MaxLiveTokens.
func NewTokenStore(maxLive int, now func() time.Time) *TokenStore {
	if maxLive <= 0 {
		maxLive = MaxLiveTokens
	}
	if now == nil {
		now = time.Now
	}
	return &TokenStore{maxLive: maxLive, now: now}
}

// Issue mints a new tbt_ token (32 random bytes, base64url) bound to grant and returns a revoke func.
func (s *TokenStore) Issue(grant TaskGrant) (token string, revoke func(), err error) {
	grant.Turn = strings.TrimSpace(grant.Turn)
	grant.Claim = strings.TrimSpace(grant.Claim)
	grant.Member = strings.TrimSpace(grant.Member)
	if grant.Turn == "" || grant.Claim == "" || grant.Member == "" {
		return "", nil, errors.New("relay: task grant requires turn, claim, and member")
	}
	if grant.Deadline.IsZero() {
		return "", nil, errors.New("relay: task grant requires deadline")
	}

	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", nil, fmt.Errorf("relay: generate task token: %w", err)
	}
	tok := TokenPrefix + base64.RawURLEncoding.EncodeToString(raw[:])

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.sweepLocked(now)
	if !grant.Deadline.After(now) {
		return "", nil, errors.New("relay: task grant deadline already passed")
	}
	if len(s.entries) >= s.maxLive {
		return "", nil, ErrTooManyTokens
	}
	s.entries = append(s.entries, tokenEntry{token: tok, grant: grant, revoked: make(chan struct{})})
	var once sync.Once
	return tok, func() { once.Do(func() { s.Revoke(tok) }) }, nil
}

// Validate checks whether token is currently live and returns its bound TaskGrant and a channel
// that closes if the token is revoked while a request is in flight.
func (s *Server) validateWithCancel(token string) (TaskGrant, <-chan struct{}, bool) {
	return s.tokens.validateWithCancel(token)
}

func (s *TokenStore) validateWithCancel(token string) (TaskGrant, <-chan struct{}, bool) {
	if !strings.HasPrefix(token, TokenPrefix) {
		return TaskGrant{}, nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.sweepLocked(now)

	tokBytes := []byte(token)
	var matched tokenEntry
	found := false
	for _, e := range s.entries {
		if subtle.ConstantTimeCompare([]byte(e.token), tokBytes) == 1 {
			matched = e
			found = true
		}
	}
	if !found || !matched.grant.Deadline.After(now) {
		return TaskGrant{}, nil, false
	}
	return matched.grant, matched.revoked, true
}

// Validate checks whether token is currently live and returns its bound TaskGrant.
func (s *TokenStore) Validate(token string) (TaskGrant, bool) {
	g, _, ok := s.validateWithCancel(token)
	return g, ok
}

// Revoke deletes token if present and closes its revocation channel.
func (s *TokenStore) Revoke(token string) {
	if token == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tokBytes := []byte(token)
	kept := s.entries[:0]
	for _, e := range s.entries {
		if subtle.ConstantTimeCompare([]byte(e.token), tokBytes) != 1 {
			kept = append(kept, e)
		} else {
			close(e.revoked)
		}
	}
	s.entries = kept
}

// RevokeTurn revokes every live token bound to turn.
func (s *TokenStore) RevokeTurn(turn string) {
	if turn == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.entries[:0]
	for _, e := range s.entries {
		if e.grant.Turn != turn {
			kept = append(kept, e)
		} else {
			close(e.revoked)
		}
	}
	s.entries = kept
}

// RevokeAll drops every active token (used on shutdown).
func (s *TokenStore) RevokeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.entries {
		close(e.revoked)
	}
	s.entries = nil
}

// LiveCount returns the number of non-expired tokens currently held.
func (s *TokenStore) LiveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(s.now())
	return len(s.entries)
}

func (s *TokenStore) sweepLocked(now time.Time) {
	kept := s.entries[:0]
	for _, e := range s.entries {
		if e.grant.Deadline.After(now) {
			kept = append(kept, e)
		} else {
			close(e.revoked)
		}
	}
	s.entries = kept
}
