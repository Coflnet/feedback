package main

import (
	"errors"
	"testing"
	"time"
)

func acceptWithEmail(t *testing.T, handler *DatabaseHandler, email string, receivedAt time.Time) *LegalAction {
	t.Helper()
	action := acceptTestAction(t, handler, "withdrawal", receivedAt)
	if err := handler.db.Model(action).Update("email", email).Error; err != nil {
		t.Fatal(err)
	}
	return action
}

func receiptRow(t *testing.T, handler *DatabaseHandler, reference string) LegalReceiptOutbox {
	t.Helper()
	var row LegalReceiptOutbox
	if err := handler.db.First(&row, "legal_action_reference = ?", reference).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

// settle reads a just written row. CockroachDB resolves write intents
// asynchronously, and SKIP LOCKED passes over a row that still has one.
func settle(t *testing.T, handler *DatabaseHandler, references ...string) {
	t.Helper()
	for _, reference := range references {
		receiptRow(t, handler, reference)
	}
}

// claimOrderTests race a retry with three attempts, 30 minutes behind, against
// a new mail due one minute ago.
var claimOrderTests = map[string]struct {
	retryDueSince time.Duration
	wantRetry     bool
}{
	"new mail before a recent retry": {20 * time.Minute, false},
	"old retry before a new mail":    {time.Hour, true},
}

func TestCockroachReceiptClaimOrder(t *testing.T) {
	handler := cancellationTestDB(t)
	for name, test := range claimOrderTests {
		t.Run(name, func(t *testing.T) {
			now := time.Now().UTC()
			retried := acceptTestAction(t, handler, "withdrawal", now.Add(-test.retryDueSince))
			if err := handler.db.Model(&LegalReceiptOutbox{}).
				Where("legal_action_reference = ?", retried.Reference).
				Update("attempt_count", 3).Error; err != nil {
				t.Fatal(err)
			}
			fresh := acceptTestAction(t, handler, "withdrawal", now.Add(-time.Minute))
			settle(t, handler, retried.Reference, fresh.Reference)

			jobs, err := handler.ClaimLegalReceiptOutbox(now, receiptLease, 1)

			if err != nil || len(jobs) != 1 || (jobs[0].LegalActionReference == retried.Reference) != test.wantRetry {
				t.Fatalf("claimed %#v (%v), want the retry: %v", jobs, err, test.wantRetry)
			}
		})
	}
}

func TestCockroachContactMailClaimOrder(t *testing.T) {
	handler := cancellationTestDB(t)
	for name, test := range claimOrderTests {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(func() { handler.db.Where("email = ?", "order@example.com").Delete(&ContactEmailOutbox{}) })
			now := time.Now().UTC()
			mails := []ContactEmailOutbox{
				{Email: "order@example.com", Message: "retried", CreatedAt: now, NextAttemptAt: now.Add(-test.retryDueSince), AttemptCount: 3},
				{Email: "order@example.com", Message: "fresh", CreatedAt: now, NextAttemptAt: now.Add(-time.Minute)},
			}
			if err := handler.db.Create(&mails).Error; err != nil {
				t.Fatal(err)
			}
			// Read first, so no write intent makes SKIP LOCKED pass over a row.
			if err := handler.db.Find(&[]ContactEmailOutbox{}).Error; err != nil {
				t.Fatal(err)
			}

			jobs, err := handler.ClaimContactEmailOutbox(now, contactEmailLease, 1)

			if err != nil || len(jobs) != 1 || (jobs[0].Message == "retried") != test.wantRetry {
				t.Fatalf("claimed %#v (%v), want the retry: %v", jobs, err, test.wantRetry)
			}
		})
	}
}

func TestCockroachReceiptCountIgnoresCasePlusTagAndOldOnes(t *testing.T) {
	handler := cancellationTestDB(t)
	now := time.Now().UTC()
	sent := map[string]time.Time{
		"Bomb.Target@Example.com":     now.Add(-time.Hour),
		"bomb.target+a@example.com":   now.Add(-time.Hour),
		"BOMB.TARGET+b+c@example.com": now.Add(-23 * time.Hour),
		"bomb.target+old@example.com": now.Add(-25 * time.Hour),
		"bombxtarget@example.com":     now.Add(-time.Hour),
		"bomb.target@example.org":     now.Add(-time.Hour),
	}
	for email, at := range sent {
		action := acceptWithEmail(t, handler, email, now.Add(-48*time.Hour))
		if err := handler.MarkLegalReceiptSent(receiptRow(t, handler, action.Reference).ID, at); err != nil {
			t.Fatal(err)
		}
	}
	action := acceptWithEmail(t, handler, "bomb.target+unsent@example.com", now)

	since := now.Add(-receiptThrottleWindow)
	count, err := handler.CountReceiptsSentSince(action, since)

	if err != nil || count != 3 {
		t.Fatalf("count = %d (%v), want 3", count, err)
	}
	for _, field := range []*string{&action.Action, &action.Name, &action.ContractIdentifier, &action.Declaration} {
		original := *field
		*field += " changed"
		if count, err := handler.CountReceiptsSentSince(action, since); err != nil || count != 0 {
			t.Fatalf("count for %q = %d (%v), want 0", *field, count, err)
		}
		*field = original
	}
}

func TestCockroachOnlySixthIdenticalReceiptIsPostponed(t *testing.T) {
	handler := cancellationTestDB(t)
	now := time.Now().UTC()
	for range receiptsPerDeclaration {
		action := acceptWithEmail(t, handler, "victim@example.com", now.Add(-time.Hour))
		if err := handler.MarkLegalReceiptSent(receiptRow(t, handler, action.Reference).ID, now); err != nil {
			t.Fatal(err)
		}
	}
	sixth := acceptWithEmail(t, handler, "Victim+six@example.com", now)
	other := acceptWithEmail(t, handler, sixth.Email, now)
	if err := handler.db.Model(other).Update("contract_identifier", "sub_2").Error; err != nil {
		t.Fatal(err)
	}
	mailer := &scriptedMailer{}
	settle(t, handler, sixth.Reference, other.Reference)

	NewLegalReceiptWorker(handler, mailer).ProcessOnce(time.Now().UTC())

	row := receiptRow(t, handler, sixth.Reference)
	if receiptRow(t, handler, other.Reference).SentAt == nil {
		t.Fatal("receipt for another contract was delayed")
	}
	if mailer.staffSends != 2 || mailer.receiptSends != 1 || row.SentAt != nil ||
		row.StaffSentAt == nil || !row.NextAttemptAt.After(now) {
		t.Fatalf("staff=%d receipt=%d row=%#v", mailer.staffSends, mailer.receiptSends, row)
	}
}

func TestCockroachRepeatedFeedbackIsADuplicate(t *testing.T) {
	handler := cancellationTestDB(t)
	t.Cleanup(func() { handler.db.Unscoped().Where("\"user\" = ?", "dup-test").Delete(&Feedback{}) })
	save := func(text string) error { return handler.SaveFeedback(&Feedback{Feedback: text, User: "dup-test"}) }
	for _, text := range []string{"first", "second"} {
		if err := save(text); err != nil {
			t.Fatal(err)
		}
	}
	if err := save("second"); !errors.Is(err, ErrDuplicateFeedback) {
		t.Fatalf("repeating the last feedback: %v", err)
	}
}
