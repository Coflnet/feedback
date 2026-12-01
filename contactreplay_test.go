package main

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
)

type memoryChallengeStore struct {
	mu   sync.Mutex
	used map[string]time.Time
	err  error
}

func newMemoryChallengeStore() *memoryChallengeStore {
	return &memoryChallengeStore{used: make(map[string]time.Time)}
}

func (s *memoryChallengeStore) ConsumeContactChallenge(challenge string, expiresAt time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return false, s.err
	}
	if _, exists := s.used[challenge]; exists {
		return false, nil
	}
	s.used[strings.Clone(challenge)] = expiresAt
	return true, nil
}

func (s *memoryChallengeStore) PurgeExpiredContactChallenges(now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	for challenge, expiry := range s.used {
		if !expiry.After(now) {
			delete(s.used, challenge)
		}
	}
	return nil
}

func TestContactChallengeReplayAcrossHandlers(t *testing.T) {
	first, firstHandler := newContactApp(t)
	second, secondHandler := newContactApp(t)
	secondHandler.challengeStore = firstHandler.challengeStore
	form := validSolvedForm(t, first, "Jane", "jane@example.com", "Hello project team")
	if code := postForm(t, first, form); code != http.StatusOK {
		t.Fatalf("first submit: %d", code)
	}
	if code := postForm(t, second, form); code != http.StatusBadRequest {
		t.Fatalf("replay through second handler: %d", code)
	}
}

func TestContactChallengeCannotBeReusedAcrossRoutes(t *testing.T) {
	app, handler := newContactApp(t)
	handler.legalStore = &memoryLegalActionStore{}
	handler.legalActionsConfigured = true
	handler.legalRetentionYears = 6
	app.Post("/api/legal-action", handler.postLegalAction)
	form := validSolvedForm(t, app, "Jane", "jane@example.com", "Hello project team")
	if code := postForm(t, app, form); code != http.StatusOK {
		t.Fatalf("contact submit: %d", code)
	}
	legal := url.Values{}
	for key, values := range form {
		legal[key] = append([]string(nil), values...)
	}
	legal.Set("action", "withdrawal")
	legal.Set("submissionId", "8ce4f2f7-cfca-4b2d-8649-b4143b6c8f7a")
	legal.Set("language", "en")
	legal.Set("contract", "Order 123")
	if code, _ := postLegalAction(t, app, legal); code != http.StatusBadRequest {
		t.Fatalf("cross-route replay: %d", code)
	}
}

func TestChallengeStoreFailureFailsClosed(t *testing.T) {
	app, handler := newContactApp(t)
	handler.challengeStore.(*memoryChallengeStore).err = errors.New("database unavailable")
	form := validSolvedForm(t, app, "Jane", "jane@example.com", "Hello project team")
	errorsBefore := counterValue(errorsCounter)
	if code := postForm(t, app, form); code != fiber.StatusServiceUnavailable {
		t.Fatalf("storage failure: got %d, want 503", code)
	}
	if got := counterValue(errorsCounter) - errorsBefore; got != 1 {
		t.Fatalf("storage failure raised the alerting counter by %v, want 1", got)
	}
	if got := len(handler.contactMailStore.(*memoryContactMailStore).queued); got != 0 {
		t.Fatalf("queued %d messages after replay store failure", got)
	}
}

func TestExpiredChallengeStaysRejectedAfterReplayCleanup(t *testing.T) {
	app, handler := newContactApp(t)
	form := validSolvedForm(t, app, "Jane", "jane@example.com", "Hello project team")
	timestamp := time.Now().Add(-contactChallengeTTL).Unix()
	form.Set("ts", strconv.FormatInt(timestamp, 10))
	form.Set("sig", handler.sign(form.Get("challenge"), timestamp, handler.difficulty))
	expiry := time.Unix(timestamp, 0).Add(contactChallengeTTL)
	if _, err := handler.challengeStore.ConsumeContactChallenge(form.Get("challenge"), expiry); err != nil {
		t.Fatal(err)
	}
	if err := handler.challengeStore.PurgeExpiredContactChallenges(time.Now()); err != nil {
		t.Fatal(err)
	}
	if status := postForm(t, app, form); status != http.StatusBadRequest {
		t.Fatalf("expired challenge after cleanup: got %d, want 400", status)
	}
}
