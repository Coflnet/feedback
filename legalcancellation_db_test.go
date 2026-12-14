package main

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func cancellationTestDB(t *testing.T) *DatabaseHandler {
	t.Helper()
	dsn := os.Getenv("COCKROACH_CANCELLATION_TEST_CONNECTION")
	if dsn == "" {
		t.Skip("COCKROACH_CANCELLATION_TEST_CONNECTION is not set to a disposable test database")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	var databaseName string
	if err := db.Raw("SELECT current_database()").Scan(&databaseName).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(databaseName, "feedback_cancellation_test") {
		t.Fatalf("refusing non-test database %q", databaseName)
	}
	handler := &DatabaseHandler{db: db}
	if err := handler.migrations(); err != nil {
		t.Fatal(err)
	}
	return handler
}

func acceptTestAction(t *testing.T, handler *DatabaseHandler, kind string, receivedAt time.Time) *LegalAction {
	t.Helper()
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	id := hex.EncodeToString(random[:])
	expiresAt := legalActionExpiry(receivedAt, 6)
	action := &LegalAction{
		Reference:          "LA-" + id,
		SubmissionID:       id[:8] + "-0000-4000-8000-" + id[:12],
		ReceivedAt:         receivedAt,
		Action:             kind,
		Language:           "en",
		Name:               "Jane Doe",
		Email:              testCustomer,
		ContractIdentifier: "sub_1",
		TerminationType:    "ordinary",
		RequestedEnd:       "earliest",
		Declaration:        "I hereby give notice.",
		ExpiresAt:          &expiresAt,
	}
	if _, created, err := handler.AcceptLegalAction(action); err != nil || !created {
		t.Fatalf("accept failed: created=%v err=%v", created, err)
	}
	t.Cleanup(func() { deleteTestAction(handler, action.Reference) })
	return action
}

func deleteTestAction(handler *DatabaseHandler, reference string) {
	handler.db.Where("legal_action_reference = ?", reference).Delete(&LegalCancellationJob{})
	handler.db.Where("legal_action_reference = ?", reference).Delete(&LegalReceiptOutbox{})
	handler.db.Where("reference = ?", reference).Delete(&LegalAction{})
}

func cancellationJobFor(t *testing.T, handler *DatabaseHandler, reference string) (LegalCancellationJob, bool) {
	t.Helper()
	var jobs []LegalCancellationJob
	if err := handler.db.Where("legal_action_reference = ?", reference).Find(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	if len(jobs) == 0 {
		return LegalCancellationJob{}, false
	}
	return jobs[0], true
}

func receiptOutboxFor(t *testing.T, handler *DatabaseHandler, reference string) LegalReceiptOutbox {
	t.Helper()
	var outbox LegalReceiptOutbox
	if err := handler.db.Where("legal_action_reference = ?", reference).First(&outbox).Error; err != nil {
		t.Fatal(err)
	}
	return outbox
}

func claimedReferences(t *testing.T, handler *DatabaseHandler, now time.Time) []string {
	t.Helper()
	jobs, err := handler.ClaimLegalCancellationJobs(now, cancellationLease, 100)
	if err != nil {
		t.Fatal(err)
	}
	references := make([]string, len(jobs))
	for index, job := range jobs {
		references[index] = job.LegalActionReference
	}
	return references
}

func TestCockroachCancellationJobLifecycle(t *testing.T) {
	handler := cancellationTestDB(t)
	// Far in the past so jobs of other runs never sort before these.
	receivedAt := time.Date(2001, 1, 1, 12, 0, 0, 0, time.UTC)
	cancellation := acceptTestAction(t, handler, "cancellation", receivedAt)
	withdrawal := acceptTestAction(t, handler, "withdrawal", receivedAt)

	job, ok := cancellationJobFor(t, handler, cancellation.Reference)
	if !ok || !job.NextAttemptAt.Equal(receivedAt) || job.Status != jobPending {
		t.Fatalf("cancellation job not queued with the declaration: %#v", job)
	}
	if _, ok := cancellationJobFor(t, handler, withdrawal.Reference); ok {
		t.Fatal("withdrawals must not get a cancellation job")
	}

	now := receivedAt.Add(time.Minute)
	if references := claimedReferences(t, handler, now); containsString(references, cancellation.Reference) {
		t.Fatal("job was claimed before the customer receipt was sent")
	}
	outbox := receiptOutboxFor(t, handler, cancellation.Reference)
	if err := handler.MarkLegalReceiptSent(outbox.ID, now); err != nil {
		t.Fatal(err)
	}
	if references := claimedReferences(t, handler, now); !containsString(references, cancellation.Reference) {
		t.Fatalf("job was not claimed after the receipt was sent: %v", references)
	}
	if references := claimedReferences(t, handler, now); containsString(references, cancellation.Reference) {
		t.Fatal("leased job was claimed twice")
	}

	expiresAt, fallbackAt := now.Add(confirmationTokenTTL), now.Add(staffFallbackDelay)
	awaiting := cancellationChange{Status: jobAwaitingConfirmation, Contracts: `[{"id":"c1"}]`, TokenExpiresAt: &expiresAt, StaffFallbackAt: &fallbackAt}
	assertMoved(t, handler, job.ID, jobPending, awaiting, true)
	assertMoved(t, handler, job.ID, jobPending, awaiting, false)
	job = loadJob(t, handler, job.ID)
	if job.Contracts != `[{"id":"c1"}]` || !job.TokenExpiresAt.Equal(expiresAt) || !job.StaffFallbackAt.Equal(fallbackAt) {
		t.Fatalf("transition not stored: %#v", job)
	}

	token, hash, _ := newConfirmationToken()
	mailFallbackAt := fallbackAt.Add(time.Hour)
	if stored, err := handler.SetLegalCancellationToken(job.ID, hash, mailFallbackAt); err != nil || !stored {
		t.Fatalf("token not stored: %v %v", stored, err)
	}
	if job = loadJob(t, handler, job.ID); *job.TokenHash != hash || !job.StaffFallbackAt.Equal(mailFallbackAt) {
		t.Fatalf("token and fallback not stored together: %#v", job)
	}
	sentAt := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	if err := handler.MarkLegalCancellationMailSent(job.ID, mailCustomerNotice, sentAt); err != nil {
		t.Fatal(err)
	}
	if stored, _ := handler.SetLegalCancellationToken(job.ID, "replaced", fallbackAt); stored {
		t.Fatal("the token of a delivered confirmation mail must not change")
	}
	action, err := handler.LoadLegalAction(cancellation.Reference)
	if err != nil || !action.ExpiresAt.Equal(legalActionExpiry(sentAt, 6)) {
		t.Fatalf("confirmation mail did not extend retention: %v %v", action.ExpiresAt, err)
	}

	assertFound(t, handler, hashConfirmationToken(token), now, true)
	assertFound(t, handler, hashConfirmationToken(token), expiresAt, false)
	assertFound(t, handler, hashConfirmationToken("unknown"), now, false)

	if err := handler.ScheduleLegalCancellation(job.ID, jobAwaitingConfirmation, fallbackAt); err != nil {
		t.Fatal(err)
	}
	if job = loadJob(t, handler, job.ID); !job.NextAttemptAt.Equal(fallbackAt) || job.LockedUntil != nil {
		t.Fatalf("not scheduled: %#v", job)
	}
	decidedAt := now.Add(time.Hour)
	if decided, err := handler.DecideLegalCancellation(hash, jobConfirmed, `["c1"]`, decidedAt); err != nil || !decided {
		t.Fatalf("decision not stored: %v %v", decided, err)
	}
	if decided, _ := handler.DecideLegalCancellation(hash, jobRejected, "", decidedAt); decided {
		t.Fatal("a decision must be single-use")
	}
	if err := handler.ScheduleLegalCancellation(job.ID, jobAwaitingConfirmation, fallbackAt); err != nil {
		t.Fatal(err)
	}
	job = loadJob(t, handler, job.ID)
	if job.Status != jobConfirmed || job.Selected != `["c1"]` || !job.NextAttemptAt.Equal(decidedAt) || !job.DecidedAt.Equal(decidedAt) {
		t.Fatalf("a stale schedule postponed the confirmation: %#v", job)
	}
	assertFound(t, handler, hash, decidedAt, true)

	assertMoved(t, handler, job.ID, jobConfirmed, cancellationChange{Status: jobProcessing}, true)
	if err := handler.SaveLegalCancellationProgress(job.ID, jobProcessing, `{"contracts":[]}`); err != nil {
		t.Fatal(err)
	}
	if job = loadJob(t, handler, job.ID); job.Result != `{"contracts":[]}` {
		t.Fatalf("progress not saved: %q", job.Result)
	}
	assertMoved(t, handler, job.ID, jobProcessing, cancellationChange{Status: jobDone, Result: `{"outcome":"done"}`, CompletedAt: &sentAt}, true)
	if err := handler.SaveLegalCancellationProgress(job.ID, jobProcessing, `{"outcome":"stale"}`); err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{mailStaffResult, mailCustomerResult, mailCustomerResult} {
		if err := handler.MarkLegalCancellationMailSent(job.ID, column, sentAt); err != nil {
			t.Fatal(err)
		}
	}
	if err := handler.MarkLegalCancellationMailSent(job.ID, "name; DROP TABLE legal_actions", sentAt); err == nil {
		t.Fatal("unknown mail columns must be refused")
	}
	if err := handler.FinishLegalCancellation(job.ID, sentAt); err != nil {
		t.Fatal(err)
	}
	job = loadJob(t, handler, job.ID)
	if job.Result != `{"outcome":"done"}` || job.FinishedAt == nil || job.ResultSentAt == nil || job.StaffResultSentAt == nil {
		t.Fatalf("result overwritten or job not finished: %#v", job)
	}
	if references := claimedReferences(t, handler, sentAt.Add(time.Hour)); containsString(references, cancellation.Reference) {
		t.Fatal("finished job was claimed again")
	}
}

func assertMoved(t *testing.T, handler *DatabaseHandler, id uint64, from string, change cancellationChange, want bool) {
	t.Helper()
	moved, err := handler.TransitionLegalCancellation(id, from, change)
	if err != nil || moved != want {
		t.Fatalf("transition %s -> %s: moved=%v err=%v, want %v", from, change.Status, moved, err, want)
	}
}

func assertFound(t *testing.T, handler *DatabaseHandler, hash string, now time.Time, want bool) {
	t.Helper()
	job, err := handler.FindLegalCancellationByToken(hash, now)
	if err != nil || (job != nil) != want {
		t.Fatalf("token lookup at %v: job=%v err=%v, want found=%v", now, job != nil, err, want)
	}
}

func loadJob(t *testing.T, handler *DatabaseHandler, id uint64) LegalCancellationJob {
	t.Helper()
	job, err := handler.LoadLegalCancellationJob(id)
	if err != nil {
		t.Fatal(err)
	}
	return *job
}

func TestCockroachPurgeDeletesCancellationJobs(t *testing.T) {
	handler := cancellationTestDB(t)
	receivedAt := time.Date(2001, 1, 1, 12, 0, 0, 0, time.UTC)
	action := acceptTestAction(t, handler, "cancellation", receivedAt)
	outbox := receiptOutboxFor(t, handler, action.Reference)
	if err := handler.MarkLegalReceiptSent(outbox.ID, receivedAt); err != nil {
		t.Fatal(err)
	}
	if _, ok := cancellationJobFor(t, handler, action.Reference); !ok {
		t.Fatal("job missing")
	}

	deleted, err := handler.PurgeExpiredLegalActions(legalActionExpiry(receivedAt, 6).Add(time.Second))
	if err != nil {
		t.Fatalf("purge failed (FK from the cancellation job?): %v", err)
	}
	if deleted < 1 {
		t.Fatalf("deleted %d actions", deleted)
	}
	if _, ok := cancellationJobFor(t, handler, action.Reference); ok {
		t.Fatal("cancellation job survived the purge")
	}
	var remaining int64
	handler.db.Model(&LegalAction{}).Where("reference = ?", action.Reference).Count(&remaining)
	if remaining != 0 {
		t.Fatal("legal action survived the purge")
	}
}

func TestCockroachOldestPendingCancellationIgnoresJobsWaitingForTheOwner(t *testing.T) {
	handler := cancellationTestDB(t)
	// The database is disposable (see cancellationTestDB); other jobs would
	// make the minimum meaningless.
	if err := handler.db.Where("1 = 1").Delete(&LegalCancellationJob{}).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	waiting := acceptTestAction(t, handler, "cancellation", time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC))
	waitingJob, _ := cancellationJobFor(t, handler, waiting.Reference)
	fallbackAt := now.Add(time.Hour)
	assertMoved(t, handler, waitingJob.ID, jobPending, cancellationChange{Status: jobAwaitingConfirmation, StaffFallbackAt: &fallbackAt}, true)
	for _, column := range []string{mailStaffNotice, mailCustomerNotice} {
		if err := handler.MarkLegalCancellationMailSent(waitingJob.ID, column, now); err != nil {
			t.Fatal(err)
		}
	}
	queuedAt := time.Date(2000, 6, 1, 0, 0, 0, 0, time.UTC)
	queued := acceptTestAction(t, handler, "cancellation", queuedAt)
	queuedJob, _ := cancellationJobFor(t, handler, queued.Reference)

	oldest, err := handler.OldestPendingLegalCancellation(now)
	if err != nil || oldest == nil || !oldest.Equal(queuedAt) {
		t.Fatalf("a job waiting for the owner must not count: oldest=%v err=%v", oldest, err)
	}
	if err := handler.FinishLegalCancellation(queuedJob.ID, now); err != nil {
		t.Fatal(err)
	}
	if oldest, _ = handler.OldestPendingLegalCancellation(now); oldest != nil {
		t.Fatalf("only a job waiting for the owner is left: %v", oldest)
	}
	oldest, _ = handler.OldestPendingLegalCancellation(fallbackAt)
	if oldest == nil || !oldest.Equal(fallbackAt) {
		t.Fatalf("a due staff fallback counts from when it was due: %v", oldest)
	}
}
