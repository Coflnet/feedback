package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gofiber/fiber/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	contactCounter = promauto.NewCounter(prometheus.CounterOpts{
		Name: "contact_form_total",
		Help: "the times a contact form message was accepted and forwarded",
	})

	contactSpamCounter = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "contact_form_spam_total",
		Help: "the times a contact form message was rejected as spam",
	}, []string{"layer"})
)

// contactChallengeTTL is how long a proof-of-work challenge stays valid after
// it was issued. Long enough for a human to fill the form, short enough that
// harvested challenges become useless quickly.
const contactChallengeTTL = 20 * time.Minute

// contactMinFillSeconds is the minimum time between requesting a challenge and
// submitting the form. Humans need at least a few seconds to type; bots that
// pipeline challenge->submit trip this.
const contactMinFillSeconds = 3

type ContactChallengeStore interface {
	ConsumeContactChallenge(string, time.Time) (bool, error)
	PurgeExpiredContactChallenges(time.Time) error
}

// ContactHandler holds the challenge signer and shared replay store for both forms.
type ContactHandler struct {
	secret                 []byte
	difficulty             int
	legalStore             LegalActionStore
	legalActionsConfigured bool
	legalRetentionYears    int
	contactMailStore       ContactEmailOutboxStore
	contactMailConfigured  bool
	challengeStore         ContactChallengeStore
}

func NewContactHandler(legalStore ...LegalActionStore) *ContactHandler {
	secret := []byte(os.Getenv("CONTACT_CHALLENGE_SECRET"))
	if len(secret) == 0 {
		// No secret configured: generate an ephemeral one. Challenges won't
		// survive a restart, but they expire within minutes anyway.
		secret = make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			panic(fmt.Sprintf("could not generate contact challenge secret: %v", err))
		}
		slog.Warn("CONTACT_CHALLENGE_SECRET not set; using an ephemeral random secret")
	}

	difficulty := 4
	if v := os.Getenv("CONTACT_POW_DIFFICULTY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 8 {
			difficulty = n
		}
	}

	h := &ContactHandler{
		secret:     secret,
		difficulty: difficulty,
	}
	if len(legalStore) > 0 {
		h.legalStore = legalStore[0]
		h.contactMailStore, _ = legalStore[0].(ContactEmailOutboxStore)
		h.challengeStore, _ = legalStore[0].(ContactChallengeStore)
	}
	if h.challengeStore != nil {
		go h.cleanupLoop()
	}
	return h
}

// cleanupLoop removes expired replay keys from shared storage.
func (h *ContactHandler) cleanupLoop() {
	ticker := time.NewTicker(contactChallengeTTL)
	defer ticker.Stop()
	for range ticker.C {
		if err := h.challengeStore.PurgeExpiredContactChallenges(time.Now().UTC()); err != nil {
			slog.Error("purging expired contact challenges failed")
		}
	}
}

// challengeResponse is what the browser fetches before it can submit the form.
type challengeResponse struct {
	Challenge  string `json:"challenge"`
	Timestamp  int64  `json:"ts"`
	Signature  string `json:"sig"`
	Difficulty int    `json:"difficulty"`
	MinFill    int    `json:"minFill"` // seconds the client must wait before submitting
}

// sign returns the HMAC that binds a challenge string to the timestamp and
// difficulty, so the client can't tamper with any of them.
func (h *ContactHandler) sign(challenge string, ts int64, difficulty int) string {
	mac := hmac.New(sha256.New, h.secret)
	fmt.Fprintf(mac, "%s|%d|%d", challenge, ts, difficulty)
	return hex.EncodeToString(mac.Sum(nil))
}

// getChallenge issues a fresh, signed proof-of-work challenge.
func (h *ContactHandler) getChallenge(c *fiber.Ctx) error {
	c.Set("Cache-Control", "no-store")
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return fiber.NewError(http.StatusInternalServerError, "could not generate challenge")
	}
	challenge := hex.EncodeToString(raw)
	ts := time.Now().Unix()

	return c.JSON(challengeResponse{
		Challenge:  challenge,
		Timestamp:  ts,
		Signature:  h.sign(challenge, ts, h.difficulty),
		Difficulty: h.difficulty,
		MinFill:    contactMinFillSeconds,
	})
}

// verifyPoW checks that sha256(challenge + nonce) has `difficulty` leading
// hex zeros. This is the same computation the browser performs.
func verifyPoW(challenge, nonce string, difficulty int) bool {
	sum := sha256.Sum256([]byte(challenge + nonce))
	h := hex.EncodeToString(sum[:])
	prefix := strings.Repeat("0", difficulty)
	return strings.HasPrefix(h, prefix)
}

// dropSilent handles the layers a legitimate human never trips (honeypot,
// content blacklist). It returns 200 so bots can't tell they were caught and
// don't retry with tweaks; the message is silently discarded.
func (h *ContactHandler) dropSilent(c *fiber.Ctx, layer, reason string) error {
	contactSpamCounter.WithLabelValues(layer).Inc()
	slog.Warn("contact form silently dropped", "layer", layer, "reason", reason, "ip", c.IP())
	return c.SendStatus(http.StatusOK)
}

// rejectBad handles protocol failures (missing/forged/expired challenge, bad
// proof-of-work, replay, malformed fields). A correct browser client should
// never hit these, so we return 400 — that lets a real client surface an error
// and retry instead of showing a false "message sent".
func (h *ContactHandler) rejectBad(c *fiber.Ctx, layer, reason string) error {
	contactSpamCounter.WithLabelValues(layer).Inc()
	slog.Warn("contact form rejected", "layer", layer, "reason", reason, "ip", c.IP())
	return c.Status(http.StatusBadRequest).SendString("request rejected")
}

func (h *ContactHandler) validateChallenge(c *fiber.Ctx) (string, string) {
	challenge := c.FormValue("challenge")
	sig := c.FormValue("sig")
	nonce := c.FormValue("nonce")
	tsStr := c.FormValue("ts")
	difficulty := h.difficulty

	if challenge == "" || sig == "" || nonce == "" || tsStr == "" {
		return "challenge", "missing challenge fields"
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return "challenge", "unparseable timestamp"
	}
	expected := h.sign(challenge, ts, difficulty)
	if subtle.ConstantTimeCompare([]byte(expected), []byte(sig)) != 1 {
		return "challenge", "bad signature"
	}
	age := time.Now().Unix() - ts
	if age < contactMinFillSeconds {
		return "timing", "submitted too fast"
	}
	if age >= int64(contactChallengeTTL.Seconds()) {
		return "challenge", "challenge expired"
	}
	if !verifyPoW(challenge, nonce, difficulty) {
		return "pow", "invalid proof of work"
	}

	if h.challengeStore == nil {
		return "storage", "challenge replay storage unavailable"
	}
	accepted, err := h.challengeStore.ConsumeContactChallenge(challenge, time.Unix(ts, 0).Add(contactChallengeTTL))
	if err != nil {
		slog.Error("storing used contact challenge failed", "err", err)
		errorsCounter.Inc()
		return "storage", "challenge replay storage unavailable"
	}
	if !accepted {
		return "replay", "challenge reused"
	}
	return "", ""
}

const formBodyLimit = 128 * 1024

func (h *ContactHandler) postContact(c *fiber.Ctx) error {
	if len(c.Request().Body()) > formBodyLimit {
		return fiber.ErrRequestEntityTooLarge
	}
	// Layer 1: honeypot. The form ships a hidden field named "website" that a
	// human never sees or fills. Any value means an automated submitter.
	if strings.TrimSpace(c.FormValue("website")) != "" {
		return h.dropSilent(c, "honeypot", "honeypot field filled")
	}

	// Layer 2: proof-of-work challenge. Validate the signed challenge, its age
	// and the submitted solution.
	if layer, reason := h.validateChallenge(c); layer != "" {
		if layer == "storage" {
			return fiber.NewError(http.StatusServiceUnavailable, "challenge storage unavailable")
		}
		return h.rejectBad(c, layer, reason)
	}

	// Read the actual message fields.
	name := strings.TrimSpace(c.FormValue("name"))
	email := strings.TrimSpace(c.FormValue("email"))
	message := strings.TrimSpace(c.FormValue("message"))

	if !validFormText(name, 200) || !validFormText(message, 10000) {
		return h.rejectBad(c, "validation", "invalid name or message")
	}
	if email == "" || message == "" {
		return h.rejectBad(c, "validation", "empty required field")
	}
	if !looksLikeEmail(email) {
		return h.rejectBad(c, "validation", "invalid email")
	}

	// Layer 3: content blacklists / spam scoring. A human won't trip this, so
	// like the honeypot it is dropped silently rather than surfaced.
	if score, why := spamScore(name, email, message); score >= spamRejectThreshold {
		return h.dropSilent(c, "blacklist", fmt.Sprintf("spam score %d: %s", score, why))
	}

	if !h.contactMailConfigured || h.contactMailStore == nil {
		slog.Error("contact form email delivery is not configured")
		errorsCounter.Inc()
		return fiber.NewError(http.StatusInternalServerError, "could not deliver message")
	}
	if err := h.contactMailStore.QueueContactEmail(name, email, message); err != nil {
		slog.Error("queueing contact form email failed")
		errorsCounter.Inc()
		return fiber.NewError(http.StatusInternalServerError, "could not deliver message")
	}

	contactCounter.Inc()
	return c.SendStatus(http.StatusOK)
}

var emailRegex = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

// looksLikeEmail blocks only what could alter mail headers or the SMTP
// envelope. mail.ParseAddress is too strict: it refuses addresses that some
// providers issued, such as foo..bar@docomo.ne.jp.
func looksLikeEmail(s string) bool {
	if !validFormText(s, 254) || strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return false
	}
	return !strings.ContainsAny(s, "<>(),;") && emailRegex.MatchString(s)
}

// Form text is stored verbatim: reject invalid encoding and NUL, not SQL or HTML syntax.
func validFormText(value string, limit int) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0) && utf8.RuneCountInString(value) <= limit
}
