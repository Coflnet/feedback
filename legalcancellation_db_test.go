package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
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
	if job, ok := cancellationJobFor(t, handler, withdrawal.Reference); !ok || !job.NextAttemptAt.Equal(receivedAt) || job.Status != jobWithdrawalPending {
		t.Fatalf("withdrawal job not queued with the declaration: %#v", job)
	}

	now := receivedAt.Add(time.Minute)
	if references := claimedReferences(t, handler, now); containsString(references, cancellation.Reference) {
		t.Fatal("job was claimed before any copy was sent")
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
	if err := handler.SaveLegalCancellationProgress(job.ID, jobProcessing, `{"outcome":"stale"}`); !errors.Is(err, errJobMoved) {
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

// A refused or postponed customer receipt must hold back neither the staff mail
// with the refund deadline nor a proven cancellation.
func TestCockroachJobsOnlyWaitForTheStaffCopy(t *testing.T) {
	handler := cancellationTestDB(t)
	receivedAt := time.Date(2001, 2, 1, 12, 0, 0, 0, time.UTC)
	withdrawal := acceptTestAction(t, handler, "withdrawal", receivedAt)
	cancellation := acceptTestAction(t, handler, "cancellation", receivedAt)
	references := claimedReferences(t, handler, receivedAt)
	if containsString(references, withdrawal.Reference) || containsString(references, cancellation.Reference) {
		t.Fatal("claimed before the staff copy was sent")
	}
	for _, action := range []*LegalAction{withdrawal, cancellation} {
		if err := handler.MarkLegalStaffCopySent(receiptOutboxFor(t, handler, action.Reference).ID, receivedAt); err != nil {
			t.Fatal(err)
		}
	}

	references = claimedReferences(t, handler, receivedAt)
	if !containsString(references, withdrawal.Reference) || !containsString(references, cancellation.Reference) {
		t.Fatalf("claimed %v", references)
	}
}

// Attempts used up while waiting for the receipt must not count afterwards.
func TestCockroachReceiptReleasesTheWaitingCancellation(t *testing.T) {
	handler := cancellationTestDB(t)
	receivedAt := time.Date(2001, 3, 1, 12, 0, 0, 0, time.UTC)
	sentAt := receivedAt.Add(time.Hour)
	for kind, wantAttempts := range map[string]int{"cancellation": 0, "withdrawal": 7} {
		action := acceptTestAction(t, handler, kind, receivedAt)
		if err := handler.db.Model(&LegalCancellationJob{}).Where("legal_action_reference = ?", action.Reference).
			Updates(map[string]interface{}{"attempt_count": 7, "next_attempt_at": sentAt.Add(time.Hour)}).Error; err != nil {
			t.Fatal(err)
		}
		if sent, err := handler.LegalReceiptSent(action.Reference); err != nil || sent {
			t.Fatalf("sent=%v err=%v", sent, err)
		}
		if err := handler.MarkLegalReceiptSent(receiptOutboxFor(t, handler, action.Reference).ID, sentAt); err != nil {
			t.Fatal(err)
		}

		if sent, err := handler.LegalReceiptSent(action.Reference); err != nil || !sent {
			t.Fatalf("sent=%v err=%v", sent, err)
		}
		job, _ := cancellationJobFor(t, handler, action.Reference)
		if job.AttemptCount != wantAttempts || (kind == "cancellation" && !job.NextAttemptAt.Equal(sentAt)) {
			t.Fatalf("%s job = %#v", kind, job)
		}
	}
}

func TestCockroachRollbackFinishesWithdrawalsWithoutMail(t *testing.T) {
	handler := cancellationTestDB(t)
	worker := LegalCancellationWorker{store: handler}
	now := cancellationNow
	for _, path := range [][]string{
		{jobManualReview}, {jobLookupFailed}, {jobStale},
		{jobConfirmed, jobProcessing, jobDone},
		{jobConfirmed, jobProcessing, jobFailed},
	} {
		action := acceptTestAction(t, handler, "withdrawal", now)
		if err := handler.MarkLegalReceiptSent(receiptOutboxFor(t, handler, action.Reference).ID, now); err != nil {
			t.Fatal(err)
		}
		job, _ := cancellationJobFor(t, handler, action.Reference)
		assertOldWorkerFinishesSilently(t, handler, job.ID, now)
		for _, status := range path {
			if !worker.transition(now, &job, cancellationChange{Status: status}) {
				t.Fatal("transition failed", status)
			}
			assertOldWorkerFinishesSilently(t, handler, job.ID, now)
		}
	}
}

func assertOldWorkerFinishesSilently(t *testing.T, handler *DatabaseHandler, id uint64, now time.Time) {
	t.Helper()
	// The old claim checks the receipt and lease, but not the status.
	sent := handler.db.Model(&LegalReceiptOutbox{}).Select("legal_action_reference").Where("sent_at IS NOT NULL")
	var job LegalCancellationJob
	err := handler.db.Where("finished_at IS NULL AND next_attempt_at <= ? AND (locked_until IS NULL OR locked_until < ?)", now, now).
		Where("legal_action_reference IN (?)", sent).First(&job, id).Error
	if err != nil {
		t.Fatal(err)
	}
	// All other statuses fall through decide and reach finish in deliver.
	switch job.Status {
	case "pending", "confirmed", "processing", "not_found", "lookup_failed",
		"awaiting_confirmation", "rejected", "done", "manual_review", "failed":
		t.Errorf("old worker would process %q", job.Status)
	}
}

func TestCockroachReopensOnlyWithdrawalsFinishedWithoutStaffMail(t *testing.T) {
	handler := cancellationTestDB(t)
	since := time.Date(2002, 6, 1, 0, 0, 0, 0, time.UTC)
	due := since.Add(48 * time.Hour)
	tests := []struct {
		status   string
		finished bool
		reopened bool
	}{
		{jobWithdrawalPending, true, true},
		{jobWithdrawalReview, true, true},
		{jobWithdrawalPending, false, false},
		{jobWithdrawalReview, false, false},
		{jobWithdrawalProcessing, true, true},
		{withdrawalPrefix + jobManualReview, true, true},
		{withdrawalPrefix + jobDone, true, false},
	}
	references := make([]string, len(tests))
	for index, test := range tests {
		references[index] = acceptTestAction(t, handler, "withdrawal", since).Reference
		columns := map[string]interface{}{"status": test.status, "attempt_count": 3, "locked_until": due}
		if test.finished {
			columns["finished_at"] = since
		}
		if test.status == withdrawalPrefix+jobDone {
			columns["staff_result_sent_at"] = since
		}
		if err := handler.db.Model(&LegalCancellationJob{}).Where("legal_action_reference = ?", references[index]).
			Updates(columns).Error; err != nil {
			t.Fatal(err)
		}
	}

	if _, err := handler.QueueMissingWithdrawals(since, due); err != nil {
		t.Fatal(err)
	}

	for index, test := range tests {
		job, _ := cancellationJobFor(t, handler, references[index])
		released := job.Status == jobWithdrawalReview && job.FinishedAt == nil && job.LockedUntil == nil &&
			job.AttemptCount == 0 && job.NextAttemptAt.Equal(due)
		untouched := job.Status == test.status && job.AttemptCount == 3 && (job.FinishedAt != nil) == test.finished && job.LockedUntil != nil
		if (test.reopened && !released) || (!test.reopened && !untouched) {
			t.Errorf("%s finished=%v: job = %#v", test.status, test.finished, job)
		}
	}
}

func TestCockroachQueuesMissingWithdrawalsOnce(t *testing.T) {
	handler := cancellationTestDB(t)
	since := time.Date(2002, 1, 1, 0, 0, 0, 0, time.UTC)
	due := since.Add(48 * time.Hour)
	old := acceptTestAction(t, handler, "withdrawal", since.Add(-time.Second))
	missing := acceptTestAction(t, handler, "withdrawal", since.Add(time.Hour))
	queued := acceptTestAction(t, handler, "withdrawal", since.Add(time.Hour))
	cancellation := acceptTestAction(t, handler, "cancellation", since.Add(time.Hour))
	for _, action := range []*LegalAction{old, missing, cancellation} {
		if err := handler.db.Where("legal_action_reference = ?", action.Reference).Delete(&LegalCancellationJob{}).Error; err != nil {
			t.Fatal(err)
		}
	}

	for run := range 2 {
		if _, err := handler.QueueMissingWithdrawals(since, due); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
	}

	job, ok := cancellationJobFor(t, handler, missing.Reference)
	if !ok || job.Status != jobWithdrawalReview || job.AttemptCount != 0 || !job.NextAttemptAt.Equal(due) || !job.CreatedAt.Equal(missing.ReceivedAt) {
		t.Fatalf("job = %#v", job)
	}
	if job, _ := cancellationJobFor(t, handler, queued.Reference); !job.NextAttemptAt.Equal(queued.ReceivedAt) || job.Status != jobWithdrawalPending {
		t.Fatalf("an existing job was changed: %#v", job)
	}
	for _, action := range []*LegalAction{old, cancellation} {
		if _, ok := cancellationJobFor(t, handler, action.Reference); ok {
			t.Fatalf("%s received %v must not be queued", action.Action, action.ReceivedAt)
		}
	}
	var count int64
	if err := handler.db.Model(&LegalCancellationJob{}).Where("legal_action_reference = ?", missing.Reference).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("count=%d err=%v", count, err)
	}
}

func TestCockroachRechecksOnlyJobsWaitingForTheOwner(t *testing.T) {
	handler := cancellationTestDB(t)
	receivedAt := time.Date(2003, 1, 1, 0, 0, 0, 0, time.UTC)
	due, later := receivedAt.Add(time.Hour), receivedAt.Add(72*time.Hour)
	queue := func(status string, next time.Time, mails ...string) uint64 {
		job, _ := cancellationJobFor(t, handler, acceptTestAction(t, handler, "cancellation", receivedAt).Reference)
		assertMoved(t, handler, job.ID, jobPending, cancellationChange{Status: status, StaffFallbackAt: &later}, true)
		for _, column := range mails {
			if err := handler.MarkLegalCancellationMailSent(job.ID, column, receivedAt); err != nil {
				t.Fatal(err)
			}
		}
		if err := handler.ScheduleLegalCancellation(job.ID, status, next); err != nil {
			t.Fatal(err)
		}
		return job.ID
	}
	soon := receivedAt.Add(time.Minute)
	tests := []struct {
		name string
		id   uint64
		want time.Time
	}{
		{"waiting", queue(jobAwaitingConfirmation, later, mailCustomerNotice), due},
		{"due earlier", queue(jobAwaitingConfirmation, soon, mailCustomerNotice), soon},
		{"confirmation mail unsent", queue(jobAwaitingConfirmation, later), later},
		{"fallback sent", queue(jobAwaitingConfirmation, later, mailCustomerNotice, mailStaffFallback), later},
		{"rejected", queue(jobRejected, later, mailCustomerNotice), later},
	}

	if _, err := handler.RecheckAwaitingCancellations(due); err != nil {
		t.Fatal(err)
	}

	for _, test := range tests {
		if job := loadJob(t, handler, test.id); !job.NextAttemptAt.Equal(test.want) {
			t.Errorf("%s: next attempt %v, want %v", test.name, job.NextAttemptAt, test.want)
		}
	}
}

func TestCockroachDirectConfirmationRestartsAttemptsAndGauge(t *testing.T) {
	handler := cancellationTestDB(t)
	if err := handler.db.Where("1 = 1").Delete(&LegalCancellationJob{}).Error; err != nil {
		t.Fatal(err)
	}
	receivedAt := time.Date(2004, 1, 1, 0, 0, 0, 0, time.UTC)
	recheckedAt := receivedAt.Add(20 * time.Hour)
	job, _ := cancellationJobFor(t, handler, acceptTestAction(t, handler, "cancellation", receivedAt).Reference)
	if err := handler.db.Model(&LegalCancellationJob{}).Where("id = ?", job.ID).Update("attempt_count", 5).Error; err != nil {
		t.Fatal(err)
	}
	assertMoved(t, handler, job.ID, jobPending, cancellationChange{Status: jobAwaitingConfirmation}, true)
	if stored := loadJob(t, handler, job.ID); stored.AttemptCount != 5 {
		t.Fatalf("attempts = %d", stored.AttemptCount)
	}
	direct := cancellationChange{Status: jobConfirmed, Selected: `["c1"]`, StaffFallbackAt: &recheckedAt}
	assertMoved(t, handler, job.ID, jobAwaitingConfirmation, direct, true)

	stored := loadJob(t, handler, job.ID)
	if stored.AttemptCount != 1 || stored.Selected != `["c1"]` || stored.DecidedAt != nil {
		t.Fatalf("job = %#v", stored)
	}
	oldest, err := handler.OldestPendingLegalCancellation(recheckedAt.Add(time.Hour))
	if err != nil || oldest == nil || !oldest.Equal(recheckedAt) {
		t.Fatalf("waiting time for the owner must not count: oldest=%v err=%v", oldest, err)
	}
}

func TestCockroachNoDirectConfirmationAfterTheStaffFallback(t *testing.T) {
	handler := cancellationTestDB(t)
	receivedAt := time.Date(2005, 1, 1, 0, 0, 0, 0, time.UTC)
	job, _ := cancellationJobFor(t, handler, acceptTestAction(t, handler, "cancellation", receivedAt).Reference)
	assertMoved(t, handler, job.ID, jobPending, cancellationChange{Status: jobAwaitingConfirmation}, true)
	if err := handler.MarkLegalCancellationMailSent(job.ID, mailStaffFallback, receivedAt); err != nil {
		t.Fatal(err)
	}

	assertMoved(t, handler, job.ID, jobAwaitingConfirmation, cancellationChange{Status: jobConfirmed, Selected: `["c1"]`}, false)
	assertMoved(t, handler, job.ID, jobAwaitingConfirmation, cancellationChange{Status: jobExpired}, true)
}

// A conflict must not undo the mark: the receipt would be sent again.
func TestCockroachReceiptMarksSurviveConcurrentClaims(t *testing.T) {
	handler := cancellationTestDB(t)
	receivedAt := time.Date(2006, 1, 1, 0, 0, 0, 0, time.UTC)
	for range 20 {
		outbox := receiptOutboxFor(t, handler, acceptTestAction(t, handler, "cancellation", receivedAt).Reference)
		if err := handler.MarkLegalStaffCopySent(outbox.ID, receivedAt); err != nil {
			t.Fatal(err)
		}
		claimed := make(chan struct{})
		go func() {
			defer close(claimed)
			// Only the mark must succeed; a failed claim is repeated by the worker.
			_, _ = handler.ClaimLegalCancellationJobs(receivedAt, time.Minute, 1)
		}()
		err := handler.MarkLegalReceiptSent(outbox.ID, receivedAt)
		<-claimed
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestCockroachCancellationClaimOrder(t *testing.T) {
	handler := cancellationTestDB(t)
	if err := handler.db.Where("1 = 1").Delete(&LegalCancellationJob{}).Error; err != nil {
		t.Fatal(err)
	}
	receivedAt := time.Date(2007, 1, 1, 0, 0, 0, 0, time.UTC)
	var want []string
	for _, row := range []struct {
		status   string
		attempts int
		due      time.Duration
	}{{jobConfirmed, 0, 30 * time.Minute}, {jobPending, 0, 20 * time.Minute}, {jobPending, 6, 0}} {
		action := acceptTestAction(t, handler, "cancellation", receivedAt)
		if err := handler.MarkLegalStaffCopySent(receiptOutboxFor(t, handler, action.Reference).ID, receivedAt); err != nil {
			t.Fatal(err)
		}
		if err := handler.db.Model(&LegalCancellationJob{}).Where("legal_action_reference = ?", action.Reference).
			Updates(map[string]interface{}{"status": row.status, "attempt_count": row.attempts, "next_attempt_at": receivedAt.Add(row.due)}).Error; err != nil {
			t.Fatal(err)
		}
		want = append(want, action.Reference)
	}

	for _, reference := range want {
		jobs, err := handler.ClaimLegalCancellationJobs(receivedAt.Add(time.Hour), time.Minute, 1)
		if err != nil || len(jobs) != 1 || jobs[0].LegalActionReference != reference {
			t.Fatalf("claimed %#v, want %s, err=%v", jobs, reference, err)
		}
	}
}
