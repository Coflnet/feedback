package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
)

// endlessOutboxStore always has another due job.
type endlessOutboxStore struct {
	*memoryOutboxStore
	claimedAt []time.Time
}

func (s *endlessOutboxStore) ClaimLegalReceiptOutbox(now time.Time, _ time.Duration, limit int) ([]LegalReceiptOutbox, error) {
	s.claimedAt = append(s.claimedAt, now)
	return []LegalReceiptOutbox{{ID: 1}}, nil
}

func TestReceiptWorkerDrainsUpToTheLimitWithFreshClaimTimes(t *testing.T) {
	store := &endlessOutboxStore{memoryOutboxStore: newTestStore(newTestAction())}
	now := time.Date(2026, 7, 27, 12, 0, 0, 0, time.UTC)

	NewLegalReceiptWorker(store, &scriptedMailer{}).ProcessOnce(now)

	if len(store.claimedAt) != outboxDrainLimit {
		t.Fatalf("claimed %d jobs in one tick, want %d", len(store.claimedAt), outboxDrainLimit)
	}
	if last := store.claimedAt[len(store.claimedAt)-1]; !last.After(store.claimedAt[0]) {
		t.Fatal("every claim needs a fresh time, or leases get shorter")
	}
}

type queuedContactStore struct {
	*memoryContactEmailOutboxStore
	due, completed int
}

func (s *queuedContactStore) ClaimContactEmailOutbox(time.Time, time.Duration, int) ([]ContactEmailOutbox, error) {
	if s.due == 0 {
		return nil, nil
	}
	s.due--
	return []ContactEmailOutbox{{ID: 1}}, nil
}

func (s *queuedContactStore) CompleteContactEmail(uint64) error {
	s.completed++
	return nil
}

func TestContactWorkerDrainsAllDueJobs(t *testing.T) {
	store := &queuedContactStore{due: 3}

	NewContactEmailWorker(store, &retryContactMailer{}).ProcessOnce(time.Now().UTC())

	if store.completed != 3 {
		t.Fatalf("sent %d of 3 due mails in one tick", store.completed)
	}
}

func TestSixthIdenticalDeclarationIsPostponedAfterTheStaffCopy(t *testing.T) {
	store := newTestStore(newTestAction())
	store.recentSent = receiptsPerDeclaration
	mailer := &scriptedMailer{}
	logs := captureLogs(t)
	failures := counterValue(legalDeliveryFailures.WithLabelValues(copyReceipt))

	NewLegalReceiptWorker(store, mailer).ProcessOnce(time.Now().UTC())

	if mailer.staffSends != 1 || mailer.receiptSends != 0 || store.sent || store.retries != 1 {
		t.Fatalf("staff=%d receipt=%d sent=%v retries=%d", mailer.staffSends, mailer.receiptSends, store.sent, store.retries)
	}
	if counterValue(legalDeliveryFailures.WithLabelValues(copyReceipt)) != failures {
		t.Fatal("a postponed receipt is not a delivery failure")
	}
	if strings.Contains(logs.String(), testCustomer) || !strings.Contains(logs.String(), "repeat limit reached") {
		t.Fatalf("unexpected log: %s", logs.String())
	}
}

func TestReceiptIsSentWhenTheCountFails(t *testing.T) {
	store := newTestStore(newTestAction())
	store.countErr = errors.New("db down")
	mailer := &scriptedMailer{}

	NewLegalReceiptWorker(store, mailer).ProcessOnce(time.Now().UTC())

	if mailer.receiptSends != 1 || !store.sent {
		t.Fatalf("receipt=%d sent=%v", mailer.receiptSends, store.sent)
	}
}

func feedbackApp(store *feedbackTestStore) *fiber.App {
	app := newFiberApp()
	(&ApiHandler{databaseHandler: store}).registerFeedbackRoutes(app)
	return app
}

const validFeedbackBody = `{"feedback":"{\"additionalInformation\":\"a real comment\"}","feedbackName":"x","data":{"any":1},"unknown":true}`

func postFeedback(t *testing.T, app *fiber.App, path, client, body string) (int, string) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("CF-Connecting-IP", client)
	response, err := app.Test(request, -1)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, readBody(t, response)
}

func TestOversizedFeedbackIsRefused(t *testing.T) {
	store := &feedbackTestStore{}
	app := feedbackApp(store)
	body := `{"context":"` + strings.Repeat("a", feedbackBodyLimit) + `"}`
	errorsBefore := counterValue(errorsCounter)
	rejected := counterValue(feedbackRejectedCounter.WithLabelValues("body_too_large"))

	for _, path := range []string{"/api", "/api/songvoter-feedback", "/api/pro-skyblock-feedback"} {
		if status, _ := postFeedback(t, app, path, "203.0.113.7", body); status != http.StatusRequestEntityTooLarge {
			t.Fatalf("%s answered %d", path, status)
		}
	}
	if store.saves != 0 || counterValue(errorsCounter) != errorsBefore ||
		counterValue(feedbackRejectedCounter.WithLabelValues("body_too_large"))-rejected != 3 {
		t.Fatal("refusals must be counted as rejections only")
	}
}

func TestFeedbackWithManyErrorRecordsIsAccepted(t *testing.T) {
	store := &feedbackTestStore{}
	body := strings.Replace(validFeedbackBody, `{"any":1}`, `"`+strings.Repeat("a", 900*1024)+`"`, 1)

	if status, reply := postFeedback(t, feedbackApp(store), "/api/songvoter-feedback", "203.0.113.7", body); status != http.StatusNoContent {
		t.Fatalf("answered %d %s", status, reply)
	}
}

func TestFeedbackIsRateLimitedPerClient(t *testing.T) {
	app := feedbackApp(&feedbackTestStore{})
	path := "/api/songvoter-feedback"
	for request := 0; request < feedbackRequestsPerClient; request++ {
		if status, _ := postFeedback(t, app, path, "203.0.113.7", validFeedbackBody); status != http.StatusNoContent {
			t.Fatalf("request %d answered %d", request, status)
		}
	}
	if status, _ := postFeedback(t, app, path, "203.0.113.7", validFeedbackBody); status != http.StatusTooManyRequests {
		t.Fatalf("31st request answered %d", status)
	}
	if status, _ := postFeedback(t, app, path, "198.51.100.2", validFeedbackBody); status != http.StatusNoContent {
		t.Fatalf("another client answered %d", status)
	}
}

func TestFeedbackStoreErrorIsNotExposed(t *testing.T) {
	app := feedbackApp(&feedbackTestStore{err: errors.New("relation feedbacks secret detail")})

	for _, path := range []string{"/api", "/api/songvoter-feedback", "/api/pro-skyblock-feedback"} {
		status, body := postFeedback(t, app, path, "203.0.113.7", validFeedbackBody)
		if status != http.StatusInternalServerError || body != "could not store feedback" {
			t.Fatalf("%s: %d %s", path, status, body)
		}
	}
}

func TestPanicAnswers500AndTheAppKeepsServing(t *testing.T) {
	app := newFiberApp()
	app.Get("/boom", func(*fiber.Ctx) error { panic("jane@example.com") })
	app.Get("/health", (&ApiHandler{}).healthRequest)
	logs := captureLogs(t)

	response, err := app.Test(httptest.NewRequest(http.MethodGet, "/boom", nil), -1)
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, response)
	if response.StatusCode != http.StatusInternalServerError || strings.Contains(body, "jane") {
		t.Fatalf("%d %s", response.StatusCode, body)
	}
	if strings.Contains(logs.String(), "jane@example.com") || !strings.Contains(logs.String(), "panicked") {
		t.Fatalf("unexpected log: %s", logs.String())
	}
	response, err = app.Test(httptest.NewRequest(http.MethodGet, "/health", nil), -1)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("the app stopped serving: %v", err)
	}
}

func TestNetworkKeyGroupsAnIPv6ClientByItsNetwork(t *testing.T) {
	for address, want := range map[string]string{
		"203.0.113.7":           "203.0.113.7",
		"::ffff:203.0.113.7":    "::ffff:203.0.113.7",
		"2001:db8:1:2:aaaa::1":  "2001:db8:1:2::/64",
		"2001:db8:1:2:bbbb::99": "2001:db8:1:2::/64",
		"2001:db8:1:3::1":       "2001:db8:1:3::/64",
		"not an address":        "not an address",
	} {
		if got := networkKey(address); got != want {
			t.Errorf("networkKey(%q) = %q, want %q", address, got, want)
		}
	}
}

type countingCancellationStore struct {
	LegalCancellationStore
	due, claims int
}

func (s *countingCancellationStore) ClaimLegalCancellationJobs(time.Time, time.Duration, int) ([]LegalCancellationJob, error) {
	s.claims++
	if s.claims > s.due {
		return nil, nil
	}
	return []LegalCancellationJob{{ID: uint64(s.claims), Status: jobPending}}, nil
}

func (s *countingCancellationStore) LoadLegalAction(string) (*LegalAction, error) {
	return nil, errors.New("not needed")
}

func (s *countingCancellationStore) ScheduleLegalCancellation(uint64, string, time.Time) error {
	return nil
}

func TestCancellationWorkerDrainsAllDueJobs(t *testing.T) {
	store := &countingCancellationStore{due: 7}
	NewLegalCancellationWorker(store, nil, nil, "").processDue(context.Background())
	if store.claims != 8 {
		t.Fatalf("claims = %d, want all 7 jobs and one empty claim", store.claims)
	}
}
