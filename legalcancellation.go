package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const (
	cancellationBatchSize = 1
	// The lease covers the upstream calls (10 s each, bounded by
	// cancellationUpstreamTimeout) plus a few SMTP attempts (40 s each).
	cancellationLease           = 5 * time.Minute
	cancellationUpstreamTimeout = 2 * time.Minute
	cancellationPoll            = 10 * time.Second
	// With receiptRetryDelay the last attempt runs about two hours after
	// the first, then staff take over.
	cancellationMaxAttempts = 8
	// The staff fallback goes out this long after the confirmation mail at
	// the latest, and at least this long before the earliest renewal.
	staffFallbackDelay  = 72 * time.Hour
	staffFallbackMargin = 24 * time.Hour
	// staffFallbackMinDelay gives the owner at least this long after the
	// confirmation mail before staff are asked to act.
	staffFallbackMinDelay = 12 * time.Hour
	// Declarations received longer ago than this when the worker first sees
	// them (a backlog, e.g. after a long outage) are left to staff.
	staleDeclarationAge = 7 * 24 * time.Hour
	// requeueDelay outlasts the old pod of a rolling deployment, which accepts
	// withdrawals without a job and finishes theirs unprocessed.
	requeueDelay    = 10 * time.Minute
	requeueInterval = time.Hour
	// paymentCheckAttempts is how many attempts a job has for the payment ID
	// check before it counts as no match.
	paymentCheckAttempts = 4
	defaultConfirmOrigin = "https://coflnet.com"
)

// Job statuses. The API exposes awaiting_confirmation, confirmed,
// processing, done, rejected, failed and manual_review.
const (
	jobPending              = "pending"       // contracts not looked up yet
	jobNotFound             = "not_found"     // no active contract
	jobLookupFailed         = "lookup_failed" // the lookup kept failing: staff
	jobAwaitingConfirmation = "awaiting_confirmation"
	jobExpired              = "expired" // the link expired unused
	jobConfirmed            = "confirmed"
	jobProcessing           = "processing"
	jobDone                 = "done"
	jobManualReview         = "manual_review"
	jobFailed               = "failed"
	jobRejected             = "rejected"
	jobStale                = "stale" // received too long before processing: no automatic handling
	// Older workers finish unknown statuses without sending mail.
	withdrawalPrefix        = "withdrawal_"
	jobWithdrawalPending    = withdrawalPrefix + jobPending
	jobWithdrawalConfirmed  = withdrawalPrefix + jobConfirmed
	jobWithdrawalProcessing = withdrawalPrefix + jobProcessing
	// Staff may have settled the withdrawal already: it is never cancelled here.
	jobWithdrawalReview = withdrawalPrefix + "review"
)

var legalCancellationOutcomes = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "legal_cancellation_outcomes_total",
	Help: "automatic cancellation and withdrawal jobs entering a status, by status",
}, []string{"outcome"})

// legalCancellationFailures counts failed attempts, by stage: "upstream"
// (Payments/indexer), "staff_mail" or "customer_mail".
var legalCancellationFailures = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "legal_cancellation_failures_total",
	Help: "failed automatic cancellation and withdrawal attempts, by stage",
}, []string{"stage"})

var legalCancellationOldestPending = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "legal_cancellation_oldest_pending_seconds",
	Help: "how long the oldest automatic cancellation or withdrawal job has been waiting for the service (not for the customer), 0 when none",
})

const (
	stageUpstream     = "upstream"
	stageStaffMail    = "staff_mail"
	stageCustomerMail = "customer_mail"
)

func init() {
	for _, outcome := range []string{jobNotFound, jobLookupFailed, jobAwaitingConfirmation, jobExpired, jobStale,
		jobConfirmed, jobRejected, jobDone, jobManualReview, jobFailed} {
		legalCancellationOutcomes.WithLabelValues(outcome)
	}
	for _, stage := range []string{stageUpstream, stageStaffMail, stageCustomerMail} {
		legalCancellationFailures.WithLabelValues(stage)
	}
}

// LegalCancellationJob processes one cancellation or withdrawal declaration.
// Of a withdrawal it can only stop the renewal; staff do the rest. It stores a
// reference to the declaration, the contracts found and the decisions; the
// confirmation token is stored only as its SHA-256 hash.
type LegalCancellationJob struct {
	ID                   uint64       `gorm:"primaryKey;autoIncrement"`
	LegalActionReference string       `gorm:"not null;size:35;unique"`
	LegalAction          *LegalAction `gorm:"foreignKey:LegalActionReference;references:Reference;constraint:OnUpdate:CASCADE,OnDelete:RESTRICT"`
	CreatedAt            time.Time    `gorm:"not null"`
	NextAttemptAt        time.Time    `gorm:"not null;index"`
	LockedUntil          *time.Time   `gorm:"index"`
	AttemptCount         int          `gorm:"not null;default:0"`
	Status               string       `gorm:"not null;size:32;default:pending"`
	// Contracts is the JSON []Contract found by the lookup, with their ids.
	Contracts       string     `gorm:"type:text"`
	TokenHash       *string    `gorm:"size:64;unique"`
	TokenExpiresAt  *time.Time `gorm:"index"`
	StaffFallbackAt *time.Time
	// DecidedAt is when the address owner confirmed or rejected.
	DecidedAt *time.Time
	// Selected is the JSON list of contract ids the owner confirmed, or with
	// DecidedAt empty the one the declaration named by a payment id.
	Selected string `gorm:"type:text"`
	// Result is the JSON cancellationResult: progress while processing, the
	// outcome once CompletedAt is set.
	Result      string `gorm:"type:text"`
	CompletedAt *time.Time
	// Each mail is recorded once delivered, so retries never resend it.
	StaffNoticeSentAt    *time.Time
	CustomerNoticeSentAt *time.Time
	StaffFallbackSentAt  *time.Time
	StaffResultSentAt    *time.Time
	ResultSentAt         *time.Time
	// FinishedAt is set when nothing remains to be done.
	FinishedAt *time.Time `gorm:"index"`
}

// Mail columns of LegalCancellationJob; the customer ones extend the
// declaration's retention like the receipt.
const (
	mailStaffNotice    = "staff_notice_sent_at"
	mailCustomerNotice = "customer_notice_sent_at"
	mailStaffFallback  = "staff_fallback_sent_at"
	mailStaffResult    = "staff_result_sent_at"
	mailCustomerResult = "result_sent_at"
)

// cancellationChange is what a status transition writes besides the status.
type cancellationChange struct {
	Status    string
	Contracts string
	Result    string
	// Selected also restarts the attempt count: the lookup's attempts must not
	// use up those of the execution.
	Selected        string
	TokenExpiresAt  *time.Time
	StaffFallbackAt *time.Time
	CompletedAt     *time.Time
	FinishedAt      *time.Time
}

type LegalCancellationStore interface {
	ClaimLegalCancellationJobs(now time.Time, lease time.Duration, limit int) ([]LegalCancellationJob, error)
	LoadLegalAction(string) (*LegalAction, error)
	LoadLegalCancellationJob(id uint64) (*LegalCancellationJob, error)
	// TransitionLegalCancellation applies the change if the job still has
	// status from and reports whether it did. Attempts are counted from the
	// job's creation and again from the decision to cancel.
	TransitionLegalCancellation(id uint64, from string, change cancellationChange) (bool, error)
	// SaveLegalCancellationProgress keeps the partial result of a failed
	// attempt while the job still has the status, else it fails: nothing may
	// be cancelled for a job that was handed on.
	SaveLegalCancellationProgress(id uint64, status, result string) error
	// SetLegalCancellationToken stores the hash of a new confirmation token
	// and the staff fallback time while the confirmation mail is unsent and
	// the job awaits confirmation.
	SetLegalCancellationToken(id uint64, hash string, fallbackAt time.Time) (bool, error)
	MarkLegalCancellationMailSent(id uint64, column string, at time.Time) error
	FinishLegalCancellation(id uint64, at time.Time) error
	// ScheduleLegalCancellation releases the lease and sets the next attempt,
	// unless the status changed meanwhile (then the job stays due).
	ScheduleLegalCancellation(id uint64, status string, next time.Time) error
	// LegalReceiptSent reports whether the customer receipt was delivered.
	LegalReceiptSent(reference string) (bool, error)
	// QueueMissingWithdrawals queues withdrawals received since the given time
	// for review, due at the given time, if they have no job or one that was
	// finished without the staff result.
	QueueMissingWithdrawals(receivedSince, due time.Time) (int64, error)
	// RecheckAwaitingCancellations makes jobs that wait for the address owner
	// before their staff fallback due at the given time, never later than
	// they already are.
	RecheckAwaitingCancellations(due time.Time) (int64, error)
}

// contractFinder is what the worker needs from the contract sources.
type contractFinder interface {
	FindContracts(ctx context.Context, email string) ([]Contract, error)
	Refresh(ctx context.Context, contract Contract) (Contract, bool, error)
	Cancel(ctx context.Context, contract Contract) error
	PaymentIDs(ctx context.Context, contract Contract) ([]string, error)
}

type LegalCancellationWorker struct {
	store          LegalCancellationStore
	sources        contractFinder
	mailer         CancellationMailer
	confirmBaseURL string
	wake           chan struct{}
	// rechecked is set once the waiting jobs were queued for a new check.
	rechecked bool
}

func NewLegalCancellationWorker(store LegalCancellationStore, sources contractFinder, mailer CancellationMailer, confirmBaseURL string) *LegalCancellationWorker {
	return &LegalCancellationWorker{
		store:          store,
		sources:        sources,
		mailer:         mailer,
		confirmBaseURL: confirmBaseURL,
		wake:           make(chan struct{}, 1),
	}
}

// coverage describes what the configured sources search, for staff.
func (w *LegalCancellationWorker) coverage() lookupCoverage {
	if reporter, ok := w.sources.(coverageReporter); ok {
		return reporter.Coverage()
	}
	return lookupCoverage{}
}

// Wake makes the worker look for due jobs now, e.g. after a confirmation.
func (w *LegalCancellationWorker) Wake() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *LegalCancellationWorker) Run(ctx context.Context) {
	ticker := time.NewTicker(cancellationPoll)
	defer ticker.Stop()
	requeue := time.NewTimer(requeueDelay)
	defer requeue.Stop()
	w.processDue(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-requeue.C:
			requeue.Reset(w.queueExisting(time.Now().UTC()))
		case <-ticker.C:
			w.processDue(ctx)
		case <-w.wake:
			w.processDue(ctx)
		}
	}
}

// processDue handles due jobs one by one, so that many of them, e.g. mass
// submissions waiting for their receipt, cannot hold back the others for long.
func (w *LegalCancellationWorker) processDue(ctx context.Context) {
	drainOutbox(time.Now().UTC(), func(now time.Time) bool {
		return ctx.Err() == nil && w.ProcessOnce(ctx, now)
	})
}

// ProcessOnce reports whether there was a job to process.
func (w *LegalCancellationWorker) ProcessOnce(ctx context.Context, now time.Time) bool {
	jobs, err := w.store.ClaimLegalCancellationJobs(now, cancellationLease, cancellationBatchSize)
	if err != nil {
		slog.Error("claiming legal cancellation jobs failed")
		return false
	}
	for _, job := range jobs {
		w.processJob(ctx, now, job)
	}
	return len(jobs) > 0
}

func (w *LegalCancellationWorker) processJob(ctx context.Context, now time.Time, job LegalCancellationJob) {
	action, err := w.store.LoadLegalAction(job.LegalActionReference)
	if err != nil {
		slog.Error("loading legal action for cancellation failed", "job_id", job.ID)
		w.scheduleRetry(now, job)
		return
	}
	if !w.decide(ctx, now, &job, action) {
		return
	}
	w.deliver(now, job, action)
}

// decide runs the upstream work the status calls for. It returns false when
// the job was rescheduled or is handled elsewhere. A lookup can continue with
// the execution in the same run, so both share one timeout within the lease.
func (w *LegalCancellationWorker) decide(ctx context.Context, now time.Time, job *LegalCancellationJob, action *LegalAction) bool {
	ctx, cancel := context.WithTimeout(ctx, cancellationUpstreamTimeout)
	defer cancel()
	switch job.Status {
	case jobPending, jobWithdrawalPending, jobWithdrawalReview:
		if action.ReceivedAt.Before(now.Add(-staleDeclarationAge)) {
			return w.markStale(now, job, action)
		}
		return w.lookup(ctx, now, job, action) && w.execute(ctx, now, job, action)
	case jobAwaitingConfirmation:
		return w.recheckAwaiting(ctx, now, job, action)
	case jobConfirmed, jobProcessing, jobWithdrawalConfirmed, jobWithdrawalProcessing:
		return w.execute(ctx, now, job, action)
	}
	return true
}

// markStale ends a job of a declaration received too long ago: no lookup, no
// customer mail. Staff process a cancellation from the receipt's staff copy; a
// withdrawal still gets its staff mail, so markStale returns true for it.
func (w *LegalCancellationWorker) markStale(now time.Time, job *LegalCancellationJob, action *LegalAction) bool {
	if isWithdrawal(action) {
		return w.transition(now, job, cancellationChange{Status: jobStale})
	}
	finishedAt := time.Now().UTC()
	if w.transition(now, job, cancellationChange{Status: jobStale, FinishedAt: &finishedAt}) && job.Status == jobStale {
		slog.Warn("legal cancellation job too old for automatic processing; left to staff", "job_id", job.ID)
	}
	return false
}

func isWithdrawal(action *LegalAction) bool { return action.Action == "withdrawal" }

// deliver sends the mails the status calls for, then finishes or schedules
// the job.
func (w *LegalCancellationWorker) deliver(now time.Time, job LegalCancellationJob, action *LegalAction) {
	if isWithdrawal(action) {
		w.deliverWithdrawal(now, job, action)
		return
	}
	switch job.Status {
	case jobNotFound:
		w.deliverNotFound(now, job, action)
	case jobLookupFailed:
		w.deliverStaffOnly(now, job, mailStaffNotice, job.StaffNoticeSentAt, lookupFailedStaffEmail(action, job))
	case jobAwaitingConfirmation:
		w.deliverAwaiting(now, job, action)
	case jobRejected:
		w.deliverStaffOnly(now, job, mailStaffResult, job.StaffResultSentAt, rejectedStaffEmail(action, job))
	case jobDone, jobManualReview, jobFailed:
		w.deliverResult(now, job, action)
	default:
		w.finish(job)
	}
}

// transition moves the job to the next status. When another worker moved it
// first, job becomes the stored state and the caller continues with that.
func (w *LegalCancellationWorker) transition(now time.Time, job *LegalCancellationJob, change cancellationChange) bool {
	from, outcome := job.Status, change.Status
	if strings.HasPrefix(from, withdrawalPrefix) {
		change.Status = withdrawalPrefix + outcome
	}
	moved, err := w.store.TransitionLegalCancellation(job.ID, from, change)
	if err != nil {
		slog.Error("storing legal cancellation status failed", "job_id", job.ID, "status", change.Status)
		w.scheduleRetry(now, *job)
		return false
	}
	if !moved {
		return w.adoptStoredState(now, job)
	}
	legalCancellationOutcomes.WithLabelValues(outcome).Inc()
	slog.Info("legal cancellation status changed", "job_id", job.ID, "from", from, "to", change.Status)
	applyChange(job, change)
	return true
}

func applyChange(job *LegalCancellationJob, change cancellationChange) {
	job.Status = change.Status
	if change.Contracts != "" {
		job.Contracts = change.Contracts
	}
	if change.Result != "" {
		job.Result = change.Result
	}
	if change.Selected != "" {
		job.Selected, job.AttemptCount = change.Selected, 1
	}
	if change.TokenExpiresAt != nil {
		job.TokenExpiresAt = change.TokenExpiresAt
	}
	if change.StaffFallbackAt != nil {
		job.StaffFallbackAt = change.StaffFallbackAt
	}
	if change.CompletedAt != nil {
		job.CompletedAt = change.CompletedAt
	}
	job.FinishedAt = change.FinishedAt
}

// adoptStoredState continues with the state another worker or the API stored
// first, so only stored decisions are ever mailed.
func (w *LegalCancellationWorker) adoptStoredState(now time.Time, job *LegalCancellationJob) bool {
	stored, err := w.store.LoadLegalCancellationJob(job.ID)
	if err != nil {
		slog.Error("loading the stored legal cancellation state failed", "job_id", job.ID)
		w.scheduleRetry(now, *job)
		return false
	}
	if stored.FinishedAt != nil {
		return false
	}
	// A decision restarts the count at 0; this run is its first attempt.
	stored.AttemptCount = max(stored.AttemptCount, 1)
	*job = *stored
	return true
}

func (w *LegalCancellationWorker) deliverNotFound(now time.Time, job LegalCancellationJob, action *LegalAction) {
	if !w.sendStaff(job, mailStaffNotice, job.StaffNoticeSentAt, notFoundStaffEmail(action, job, w.coverage())) {
		w.scheduleRetry(now, job)
		return
	}
	if !w.sendCustomer(job, action, mailCustomerNotice, job.CustomerNoticeSentAt, notFoundCustomerEmail(action)) {
		w.scheduleRetry(now, job)
		return
	}
	w.finish(job)
}

func (w *LegalCancellationWorker) deliverStaffOnly(now time.Time, job LegalCancellationJob, column string, sentAt *time.Time, email cancellationEmail) {
	if !w.sendStaff(job, column, sentAt, email) {
		w.scheduleRetry(now, job)
		return
	}
	w.finish(job)
}

func (w *LegalCancellationWorker) deliverResult(now time.Time, job LegalCancellationJob, action *LegalAction) {
	result, err := decodeResult(job.Result)
	if err != nil {
		slog.Error("decoding legal cancellation result failed", "job_id", job.ID)
		w.scheduleRetry(now, job)
		return
	}
	if !w.sendStaff(job, mailStaffResult, job.StaffResultSentAt, resultStaffEmail(action, job, result)) {
		w.scheduleRetry(now, job)
		return
	}
	if !w.sendCustomer(job, action, mailCustomerResult, job.ResultSentAt, resultCustomerEmail(action, result)) {
		w.scheduleRetry(now, job)
		return
	}
	w.finish(job)
}

// deliverWithdrawal sends staff their one mail in every outcome, and the
// customer one only when their renewal was stopped.
func (w *LegalCancellationWorker) deliverWithdrawal(now time.Time, job LegalCancellationJob, action *LegalAction) {
	if job.Status == jobWithdrawalPending || job.Status == jobWithdrawalReview {
		// Reopened by QueueMissingWithdrawals during this run: look it up first.
		w.schedule(job, now)
		return
	}
	result, err := decodeResult(job.Result)
	if err != nil {
		slog.Error("decoding legal withdrawal result failed", "job_id", job.ID)
		w.scheduleRetry(now, job)
		return
	}
	if !w.sendStaff(job, mailStaffResult, job.StaffResultSentAt, withdrawalStaffEmail(action, job, result, w.coverage())) {
		w.scheduleRetry(now, job)
		return
	}
	stopped := hasState(result.Contracts, contractCancelled)
	if stopped && !w.sendCustomer(job, action, mailCustomerResult, job.ResultSentAt, withdrawalCustomerEmail(action, result)) {
		w.scheduleRetry(now, job)
		return
	}
	w.finish(job)
}

// sendStaff delivers a staff mail unless sentAt says it was delivered. At
// least once, as for the receipt: a duplicate staff mail is acceptable, a
// missing one is not.
func (w *LegalCancellationWorker) sendStaff(job LegalCancellationJob, column string, sentAt *time.Time, email cancellationEmail) bool {
	if sentAt != nil {
		return true
	}
	if err := w.mailer.SendCancellationStaff(email); err != nil {
		w.recordMailFailure(job, stageStaffMail, err)
		return false
	}
	w.markSent(job, column)
	return true
}

func (w *LegalCancellationWorker) sendCustomer(job LegalCancellationJob, action *LegalAction, column string, sentAt *time.Time, email cancellationEmail) bool {
	if sentAt != nil {
		return true
	}
	if err := w.mailer.SendCancellationCustomer(action, email); err != nil {
		w.recordMailFailure(job, stageCustomerMail, err)
		return false
	}
	w.markSent(job, column)
	return true
}

func (w *LegalCancellationWorker) markSent(job LegalCancellationJob, column string) {
	if err := w.store.MarkLegalCancellationMailSent(job.ID, column, time.Now().UTC()); err != nil {
		slog.Error("marking legal cancellation mail sent failed", "job_id", job.ID, "mail", column)
	}
}

// recordMailFailure logs without the SMTP error text, which can echo addresses.
func (w *LegalCancellationWorker) recordMailFailure(job LegalCancellationJob, stage string, err error) {
	legalCancellationFailures.WithLabelValues(stage).Inc()
	slog.Error("legal cancellation email delivery failed",
		"job_id", job.ID, "stage", stage, "attempt", job.AttemptCount, smtpErrorAttr(err))
}

func (w *LegalCancellationWorker) finish(job LegalCancellationJob) {
	if err := w.store.FinishLegalCancellation(job.ID, time.Now().UTC()); err != nil {
		slog.Error("finishing legal cancellation failed", "job_id", job.ID)
	}
}

func (w *LegalCancellationWorker) scheduleRetry(now time.Time, job LegalCancellationJob) {
	w.schedule(job, now.Add(receiptRetryDelay(job.AttemptCount)))
}

func (w *LegalCancellationWorker) schedule(job LegalCancellationJob, next time.Time) {
	if err := w.store.ScheduleLegalCancellation(job.ID, job.Status, next); err != nil {
		slog.Error("scheduling legal cancellation failed", "job_id", job.ID)
	}
}

func decodeContracts(encoded string) ([]Contract, error) {
	var contracts []Contract
	if encoded == "" {
		return nil, nil
	}
	err := json.Unmarshal([]byte(encoded), &contracts)
	return contracts, err
}

func decodeResult(encoded string) (cancellationResult, error) {
	var result cancellationResult
	if encoded == "" {
		return result, nil
	}
	err := json.Unmarshal([]byte(encoded), &result)
	return result, err
}

// PendingCancellationStore reports since when the longest-waiting job has
// been waiting for the service; nil means none.
type PendingCancellationStore interface {
	OldestPendingLegalCancellation(now time.Time) (*time.Time, error)
}

// RunCancellationPendingGauge keeps legal_cancellation_oldest_pending_seconds
// current, whether or not automatic processing is configured.
func RunCancellationPendingGauge(ctx context.Context, store PendingCancellationStore) {
	ticker := time.NewTicker(pendingGaugePoll)
	defer ticker.Stop()
	UpdateCancellationPendingGauge(store, time.Now().UTC())
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			UpdateCancellationPendingGauge(store, now.UTC())
		}
	}
}

func UpdateCancellationPendingGauge(store PendingCancellationStore, now time.Time) {
	oldest, err := store.OldestPendingLegalCancellation(now)
	if err != nil {
		slog.Error("querying oldest pending legal cancellation failed")
		return
	}
	legalCancellationOldestPending.Set(ageSeconds(oldest, now))
}
