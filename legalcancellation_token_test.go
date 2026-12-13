package main

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"
)

func TestConfirmationTokenIsRandomAndOnlyItsHashIsKept(t *testing.T) {
	token, hash, err := newConfirmationToken()
	if err != nil {
		t.Fatal(err)
	}
	other, otherHash, _ := newConfirmationToken()
	sum := sha256.Sum256([]byte(token))
	if len(token) != confirmationTokenLength || !wellFormedToken(token) || hash != hex.EncodeToString(sum[:]) {
		t.Fatalf("token %q hash %q", token, hash)
	}
	if token == other || hash == otherHash || hash == token {
		t.Fatal("tokens must be random and differ from their hash")
	}
}

func TestWellFormedToken(t *testing.T) {
	token, _, _ := newConfirmationToken()
	for _, bad := range []string{"", token[:42], token + "A", token[:42] + "=", token[:42] + "+", token[:42] + "/"} {
		if wellFormedToken(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestConfirmationLinkKeepsTheTokenInTheFragment(t *testing.T) {
	if got := confirmationLink("https://coflnet.com/", "en", "abc"); got != "https://coflnet.com/cancel-contract/confirm#t=abc" {
		t.Fatalf("en link %q", got)
	}
	if got := confirmationLink("https://coflnet.com", "de", "abc"); got != "https://coflnet.com/de/cancel-contract/confirm#t=abc" {
		t.Fatalf("de link %q", got)
	}
	if ConfirmBaseURLFromEnv("") != "https://coflnet.com" || ConfirmBaseURLFromEnv("javascript:alert(1)") != "https://coflnet.com" ||
		ConfirmBaseURLFromEnv("https://staging.coflnet.com") != "https://staging.coflnet.com" {
		t.Fatal("LEGAL_CONFIRM_BASE_URL must be an http(s) origin, default coflnet.com")
	}
}

func TestWindowLimiterResetsPerWindow(t *testing.T) {
	limiter := newWindowLimiter(2, time.Minute)
	start := cancellationNow
	if !limiter.allow("a", start) || !limiter.allow("a", start) || limiter.allow("a", start) {
		t.Fatal("third request in the window must be refused")
	}
	if !limiter.allow("b", start) {
		t.Fatal("keys are counted separately")
	}
	if !limiter.allow("a", start.Add(time.Minute)) {
		t.Fatal("a new window starts fresh")
	}
}
