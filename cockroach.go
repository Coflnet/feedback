package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

type FeedbackRequest struct {
	Feedback           string    `json:"feedback"`
	User               string    `json:"user"`
	Context            string    `json:"context"`
	FeedbackName       string    `json:"feedbackName"`
	LegacyFeedbackName string    `json:"fedbackName"`
	Timestamp          time.Time `json:"timestamp"`
}

type Feedback struct {
	gorm.Model
	Feedback               string    `json:"feedback"`
	AdditionalInformations string    `json:"additionalInformations"`
	User                   string    `json:"user"`
	Context                string    `json:"context"`
	FeedbackName           string    `json:"fedbackName"`
	Timestamp              time.Time `json:"timestamp"`
}

type ContactChallenge struct {
	Challenge string    `gorm:"primaryKey;size:32"`
	ExpiresAt time.Time `gorm:"not null;index"`
}

type DatabaseHandler struct {
	db *gorm.DB
}

// ErrDuplicateFeedback is returned when the last stored feedback matches the
// incoming one and should not be saved again. Webhook delivery can still be retried.
var ErrDuplicateFeedback = errors.New("duplicate feedback")

func NewDatabaseHandler() *DatabaseHandler {
	d := &DatabaseHandler{}
	return d
}

func (d *DatabaseHandler) Connect() error {
	slog.Debug("connecting to the database..")

	db, err := gorm.Open(postgres.Open(d.dsnString()))
	if err != nil {
		return err
	}

	d.db = db

	return d.migrations()
}

func (d *DatabaseHandler) migrations() error {
	err := d.db.AutoMigrate(
		&Feedback{},
		&LegalAction{},
		&LegalReceiptOutbox{},
		&LegalCancellationJob{},
		&ContactEmailOutbox{},
		&ContactChallenge{},
	)
	if err != nil {
		return err
	}

	return nil
}

func (d *DatabaseHandler) ConsumeContactChallenge(challenge string, expiresAt time.Time) (bool, error) {
	result := d.db.Clauses(clause.OnConflict{DoNothing: true}).Create(&ContactChallenge{
		Challenge: challenge,
		ExpiresAt: expiresAt,
	})
	return result.RowsAffected == 1, result.Error
}

func (d *DatabaseHandler) PurgeExpiredContactChallenges(now time.Time) error {
	return d.db.Where("expires_at <= ?", now).Delete(&ContactChallenge{}).Error
}

func (d *DatabaseHandler) QueueContactEmail(name, email, message string) error {
	now := time.Now().UTC()
	// The default GORM logger interpolates query values. Suppress it so the
	// submitted name/email/message never enter SQL logs.
	return d.db.Session(&gorm.Session{Logger: logger.Discard}).Create(&ContactEmailOutbox{
		Name:          name,
		Email:         email,
		Message:       message,
		CreatedAt:     now,
		NextAttemptAt: now,
	}).Error
}

func (d *DatabaseHandler) ClaimContactEmailOutbox(now time.Time, lease time.Duration, limit int) ([]ContactEmailOutbox, error) {
	var jobs []ContactEmailOutbox
	err := d.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("next_attempt_at <= ? AND (locked_until IS NULL OR locked_until < ?)", now, now).
			Order(outboxClaimOrder).
			Limit(limit).
			Find(&jobs).Error; err != nil {
			return err
		}
		if len(jobs) == 0 {
			return nil
		}
		ids := make([]uint64, len(jobs))
		lockedUntil := now.Add(lease)
		for index := range jobs {
			ids[index] = jobs[index].ID
			jobs[index].AttemptCount++
			jobs[index].LockedUntil = &lockedUntil
		}
		return tx.Model(&ContactEmailOutbox{}).
			Where("id IN ?", ids).
			Updates(map[string]interface{}{
				"attempt_count": gorm.Expr("attempt_count + 1"),
				"locked_until":  lockedUntil,
			}).Error
	})
	return jobs, err
}

func (d *DatabaseHandler) CompleteContactEmail(id uint64) error {
	return d.db.Delete(&ContactEmailOutbox{}, id).Error
}

func (d *DatabaseHandler) RetryContactEmail(id uint64, nextAttemptAt time.Time) error {
	return d.db.Model(&ContactEmailOutbox{}).
		Where("id = ?", id).
		Updates(map[string]interface{}{
			"next_attempt_at": nextAttemptAt,
			"locked_until":    nil,
		}).Error
}

func (d *DatabaseHandler) AcceptLegalAction(action *LegalAction) (*LegalAction, bool, error) {
	// The default GORM logger interpolates query values. Suppress it for this
	// transaction so declarations and email addresses cannot enter SQL logs.
	var accepted *LegalAction
	created := false
	err := d.db.Session(&gorm.Session{Logger: logger.Discard}).Transaction(func(tx *gorm.DB) error {
		result := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "submission_id"}},
			DoNothing: true,
		}).Create(action)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			var existing LegalAction
			if err := tx.Where("submission_id = ?", action.SubmissionID).First(&existing).Error; err != nil {
				return err
			}
			accepted = &existing
			return nil
		}
		receipt := &LegalReceiptOutbox{
			LegalActionReference: action.Reference,
			CreatedAt:            action.ReceivedAt,
			NextAttemptAt:        action.ReceivedAt,
		}
		if err := tx.Create(receipt).Error; err != nil {
			return err
		}
		if err := queueLegalCancellation(tx, action); err != nil {
			return err
		}
		accepted = action
		created = true
		return nil
	})
	return accepted, created, err
}

func (d *DatabaseHandler) ClaimLegalReceiptOutbox(now time.Time, lease time.Duration, limit int) ([]LegalReceiptOutbox, error) {
	var jobs []LegalReceiptOutbox
	err := d.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("sent_at IS NULL AND next_attempt_at <= ? AND (locked_until IS NULL OR locked_until < ?)", now, now).
			Order(outboxClaimOrder).
			Limit(limit).
			Find(&jobs).Error; err != nil {
			return err
		}
		if len(jobs) == 0 {
			return nil
		}
		ids := make([]uint64, len(jobs))
		lockedUntil := now.Add(lease)
		for index := range jobs {
			ids[index] = jobs[index].ID
			jobs[index].AttemptCount++
			jobs[index].LockedUntil = &lockedUntil
		}
		return tx.Model(&LegalReceiptOutbox{}).
			Where("id IN ?", ids).
			Updates(map[string]interface{}{
				"attempt_count": gorm.Expr("attempt_count + 1"),
				"locked_until":  lockedUntil,
			}).Error
	})
	return jobs, err
}

// outboxClaimOrder gives new mails a head start, so addresses that keep
// failing cannot delay others. It is bounded, so constant load cannot starve
// retries.
const outboxClaimOrder = "next_attempt_at + least(attempt_count, 6) * INTERVAL '10 minutes', id"

// cancellationClaimOrder also puts jobs ahead whose contract is to be cancelled:
// a renewal could be charged meanwhile.
const cancellationClaimOrder = "CASE WHEN status IN ('" + jobConfirmed + "', '" + jobProcessing +
	"', '" + jobWithdrawalConfirmed + "', '" + jobWithdrawalProcessing + "') THEN 0 ELSE 1 END, " + outboxClaimOrder

// CountReceiptsSentSince ignores case and "+tag" only in the email address.
func (d *DatabaseHandler) CountReceiptsSentSince(action *LegalAction, since time.Time) (int64, error) {
	var count int64
	err := d.quiet().Model(&LegalReceiptOutbox{}).
		Joins("JOIN legal_actions ON legal_actions.reference = legal_receipt_outboxes.legal_action_reference").
		Where("legal_receipt_outboxes.sent_at >= ?", since).
		Where(mailboxSQL("legal_actions.email")+" = "+mailboxSQL("?"), action.Email).
		Where("action = ? AND name = ? AND contract_identifier = ? AND declaration = ?",
			action.Action, action.Name, action.ContractIdentifier, action.Declaration).
		Count(&count).Error
	return count, err
}

func mailboxSQL(address string) string {
	return "lower(regexp_replace(" + address + ", '[+][^@]*@', '@'))"
}

func (d *DatabaseHandler) LoadLegalAction(reference string) (*LegalAction, error) {
	var action LegalAction
	if err := d.db.First(&action, "reference = ?", reference).Error; err != nil {
		return nil, err
	}
	return &action, nil
}

// OldestPendingLegalDeliveries returns the creation time of the oldest outbox
// row whose staff copy and whose customer receipt are still undelivered.
func (d *DatabaseHandler) OldestPendingLegalDeliveries() (staff, receipt *time.Time, err error) {
	staff, err = d.oldestOutboxCreatedAt("staff_sent_at IS NULL AND sent_at IS NULL")
	if err != nil {
		return nil, nil, err
	}
	receipt, err = d.oldestOutboxCreatedAt("sent_at IS NULL")
	if err != nil {
		return nil, nil, err
	}
	return staff, receipt, nil
}

func (d *DatabaseHandler) oldestOutboxCreatedAt(condition string) (*time.Time, error) {
	var oldest sql.NullTime
	err := d.db.Model(&LegalReceiptOutbox{}).
		Where(condition).
		Select("MIN(created_at)").
		Scan(&oldest).Error
	if err != nil || !oldest.Valid {
		return nil, err
	}
	return &oldest.Time, nil
}

func (d *DatabaseHandler) MarkLegalStaffCopySent(id uint64, sentAt time.Time) error {
	return d.db.Model(&LegalReceiptOutbox{}).
		Where("id = ? AND staff_sent_at IS NULL", id).
		Update("staff_sent_at", sentAt).Error
}

func (d *DatabaseHandler) MarkLegalReceiptSent(id uint64, sentAt time.Time) error {
	var outbox LegalReceiptOutbox
	err := d.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Select("legal_action_reference").
			Where("id = ? AND sent_at IS NULL", id).
			First(&outbox).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		if err := tx.Model(&LegalReceiptOutbox{}).
			Where("id = ? AND sent_at IS NULL", id).
			Updates(map[string]interface{}{
				"sent_at":      sentAt,
				"locked_until": nil,
			}).Error; err != nil {
			return err
		}
		return extendLegalActionExpiry(tx, outbox.LegalActionReference, sentAt)
	})
	if err == nil {
		d.releaseWaitingCancellation(outbox.LegalActionReference, sentAt)
	}
	return err
}

// releaseWaitingCancellation makes a job that waited for the receipt due with
// all its attempts. It stays out of the transaction that marks the receipt:
// a conflict with a claim would undo the mark and the receipt be sent twice.
// If it fails, the job runs at its next attempt.
func (d *DatabaseHandler) releaseWaitingCancellation(reference string, now time.Time) {
	err := d.quiet().Model(&LegalCancellationJob{}).
		Where("legal_action_reference = ? AND status = ? AND finished_at IS NULL", reference, jobPending).
		Updates(map[string]interface{}{"attempt_count": 0, "next_attempt_at": now}).Error
	if err != nil {
		slog.Error("releasing the cancellation waiting for its receipt failed")
	}
}

func (d *DatabaseHandler) LegalReceiptSent(reference string) (bool, error) {
	var sent int64
	err := d.quiet().Model(&LegalReceiptOutbox{}).
		Where("legal_action_reference = ? AND sent_at IS NOT NULL", reference).
		Count(&sent).Error
	return sent > 0, err
}

func (d *DatabaseHandler) RetryLegalReceipt(id uint64, nextAttemptAt time.Time) error {
	return d.db.Model(&LegalReceiptOutbox{}).
		Where("id = ? AND sent_at IS NULL", id).
		Updates(map[string]interface{}{
			"next_attempt_at": nextAttemptAt,
			"locked_until":    nil,
		}).Error
}

func extendLegalActionExpiry(tx *gorm.DB, reference string, sentAt time.Time) error {
	expiresAt := legalActionExpiry(sentAt, 6)
	return tx.Model(&LegalAction{}).
		Where("reference = ? AND (expires_at IS NULL OR expires_at < ?)", reference, expiresAt).
		Update("expires_at", expiresAt).Error
}

func (d *DatabaseHandler) PurgeExpiredLegalActions(now time.Time) (int64, error) {
	var deleted int64
	err := d.db.Session(&gorm.Session{Logger: logger.Discard}).Transaction(func(tx *gorm.DB) error {
		sentReceiptReferences := tx.Model(&LegalReceiptOutbox{}).
			Select("legal_action_reference").
			Where("sent_at IS NOT NULL")
		var references []string
		if err := tx.Model(&LegalAction{}).
			Where("expires_at IS NOT NULL AND expires_at <= ? AND legal_hold = ?", now, false).
			Where("reference IN (?)", sentReceiptReferences).
			Pluck("reference", &references).Error; err != nil || len(references) == 0 {
			return err
		}
		if err := tx.Where("legal_action_reference IN ?", references).
			Delete(&LegalCancellationJob{}).Error; err != nil {
			return err
		}
		if err := tx.Where("legal_action_reference IN ? AND sent_at IS NOT NULL", references).
			Delete(&LegalReceiptOutbox{}).Error; err != nil {
			return err
		}
		result := tx.Where("reference IN ? AND expires_at <= ? AND legal_hold = ?", references, now, false).
			Delete(&LegalAction{})
		deleted = result.RowsAffected
		return result.Error
	})
	return deleted, err
}

// queueLegalCancellation creates the automatic processing job of a
// declaration in the transaction that accepts it.
func queueLegalCancellation(tx *gorm.DB, action *LegalAction) error {
	status := jobPending
	if isWithdrawal(action) {
		status = jobWithdrawalPending
	}
	return tx.Create(&LegalCancellationJob{
		LegalActionReference: action.Reference,
		Status:               status,
		CreatedAt:            action.ReceivedAt,
		NextAttemptAt:        action.ReceivedAt,
	}).Error
}

// QueueMissingWithdrawals also reopens jobs an old worker finished
// without sending the staff result.
func (d *DatabaseHandler) QueueMissingWithdrawals(receivedSince, due time.Time) (int64, error) {
	insert := d.quiet().Exec(`INSERT INTO legal_cancellation_jobs (legal_action_reference, created_at, next_attempt_at, attempt_count, status)
		SELECT reference, received_at, ?::TIMESTAMPTZ, 0, ?::STRING FROM legal_actions
		WHERE action = 'withdrawal' AND received_at >= ?
		ON CONFLICT (legal_action_reference) DO UPDATE SET status = excluded.status, next_attempt_at = excluded.next_attempt_at,
			attempt_count = 0, finished_at = NULL, locked_until = NULL
		WHERE legal_cancellation_jobs.staff_result_sent_at IS NULL AND legal_cancellation_jobs.finished_at IS NOT NULL`,
		due, jobWithdrawalReview, receivedSince)
	return insert.RowsAffected, insert.Error
}

// RecheckAwaitingCancellations makes jobs waiting for the address owner due
// before their staff fallback.
func (d *DatabaseHandler) RecheckAwaitingCancellations(due time.Time) (int64, error) {
	update := d.quiet().Model(&LegalCancellationJob{}).
		Where("status = ? AND finished_at IS NULL AND next_attempt_at > ?", jobAwaitingConfirmation, due).
		Where("customer_notice_sent_at IS NOT NULL AND staff_fallback_sent_at IS NULL").
		Update("next_attempt_at", due)
	return update.RowsAffected, update.Error
}

// ClaimLegalCancellationJobs leases unfinished due jobs whose staff copy or
// customer receipt was delivered. A refused or postponed receipt must not hold
// back a proven cancellation or the refund deadline of a withdrawal; the lookup
// makes unproven cancellations wait for it.
func (d *DatabaseHandler) ClaimLegalCancellationJobs(now time.Time, lease time.Duration, limit int) ([]LegalCancellationJob, error) {
	var jobs []LegalCancellationJob
	err := d.quiet().Transaction(func(tx *gorm.DB) error {
		delivered := tx.Model(&LegalReceiptOutbox{}).
			Select("legal_action_reference").
			Where("sent_at IS NOT NULL OR staff_sent_at IS NOT NULL")
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("finished_at IS NULL AND next_attempt_at <= ? AND (locked_until IS NULL OR locked_until < ?)", now, now).
			Where("legal_action_reference IN (?)", delivered).
			Order(cancellationClaimOrder).
			Limit(limit).
			Find(&jobs).Error; err != nil {
			return err
		}
		if len(jobs) == 0 {
			return nil
		}
		ids := make([]uint64, len(jobs))
		lockedUntil := now.Add(lease)
		for index := range jobs {
			ids[index] = jobs[index].ID
			jobs[index].AttemptCount++
			jobs[index].LockedUntil = &lockedUntil
		}
		return tx.Model(&LegalCancellationJob{}).
			Where("id IN ?", ids).
			Updates(map[string]interface{}{
				"attempt_count": gorm.Expr("attempt_count + 1"),
				"locked_until":  lockedUntil,
			}).Error
	})
	return jobs, err
}

// quiet keeps job rows (contracts, account ids, token hashes) out of SQL logs.
func (d *DatabaseHandler) quiet() *gorm.DB {
	return d.db.Session(&gorm.Session{Logger: logger.Discard})
}

// TransitionLegalCancellation moves a job from one status to the next once;
// false means another worker or the API moved it first. Once staff were asked
// to process the job, only its owner's decision can still confirm it.
func (d *DatabaseHandler) TransitionLegalCancellation(id uint64, from string, change cancellationChange) (bool, error) {
	query := d.quiet().Model(&LegalCancellationJob{}).
		Where("id = ? AND status = ? AND finished_at IS NULL", id, from)
	if change.Selected != "" {
		query = query.Where("staff_fallback_sent_at IS NULL")
	}
	update := query.Updates(transitionColumns(change))
	return update.RowsAffected == 1, update.Error
}

func transitionColumns(change cancellationChange) map[string]interface{} {
	columns := map[string]interface{}{"status": change.Status}
	optional := map[string]interface{}{
		"contracts": change.Contracts, "result": change.Result, "selected": change.Selected,
	}
	for column, value := range optional {
		if value != "" {
			columns[column] = value
		}
	}
	times := map[string]*time.Time{
		"token_expires_at": change.TokenExpiresAt, "staff_fallback_at": change.StaffFallbackAt,
		"completed_at": change.CompletedAt, "finished_at": change.FinishedAt,
	}
	for column, value := range times {
		if value != nil {
			columns[column] = *value
		}
	}
	if change.Selected != "" {
		columns["attempt_count"] = 1
	}
	if change.FinishedAt != nil {
		columns["locked_until"] = nil
	}
	return columns
}

func (d *DatabaseHandler) SaveLegalCancellationProgress(id uint64, status, result string) error {
	update := d.quiet().Model(&LegalCancellationJob{}).
		Where("id = ? AND status = ? AND completed_at IS NULL", id, status).
		Update("result", result)
	if update.Error == nil && update.RowsAffected == 0 {
		return errJobMoved
	}
	return update.Error
}

// SetLegalCancellationToken replaces the token hash until the confirmation
// mail was delivered; afterwards the mailed token stays valid.
func (d *DatabaseHandler) SetLegalCancellationToken(id uint64, hash string, fallbackAt time.Time) (bool, error) {
	update := d.quiet().Model(&LegalCancellationJob{}).
		Where("id = ? AND status = ? AND customer_notice_sent_at IS NULL", id, jobAwaitingConfirmation).
		Updates(map[string]interface{}{"token_hash": hash, "staff_fallback_at": fallbackAt})
	return update.RowsAffected == 1, update.Error
}

func (d *DatabaseHandler) LoadLegalCancellationJob(id uint64) (*LegalCancellationJob, error) {
	var job LegalCancellationJob
	if err := d.quiet().First(&job, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &job, nil
}

// customerMailColumns are the mails sent to the customer: like the receipt,
// each keeps the declaration for the retention period after it.
var customerMailColumns = map[string]bool{mailCustomerNotice: true, mailCustomerResult: true}

var cancellationMailColumns = map[string]bool{
	mailStaffNotice: true, mailCustomerNotice: true, mailStaffFallback: true,
	mailStaffResult: true, mailCustomerResult: true,
}

func (d *DatabaseHandler) MarkLegalCancellationMailSent(id uint64, column string, at time.Time) error {
	if !cancellationMailColumns[column] {
		return fmt.Errorf("unknown cancellation mail %q", column)
	}
	return d.quiet().Transaction(func(tx *gorm.DB) error {
		var job LegalCancellationJob
		err := tx.Select("legal_action_reference").Where("id = ? AND "+column+" IS NULL", id).First(&job).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := tx.Model(&LegalCancellationJob{}).Where("id = ? AND "+column+" IS NULL", id).
			Update(column, at).Error; err != nil {
			return err
		}
		if !customerMailColumns[column] {
			return nil
		}
		return extendLegalActionExpiry(tx, job.LegalActionReference, at)
	})
}

func (d *DatabaseHandler) FinishLegalCancellation(id uint64, at time.Time) error {
	return d.db.Model(&LegalCancellationJob{}).
		Where("id = ? AND finished_at IS NULL", id).
		Updates(map[string]interface{}{
			"finished_at":  at,
			"locked_until": nil,
		}).Error
}

// ScheduleLegalCancellation releases the lease. The next attempt time is
// only set while the job still has the status the worker saw: a confirmation
// that arrived meanwhile set it to now and must not be pushed back.
func (d *DatabaseHandler) ScheduleLegalCancellation(id uint64, status string, next time.Time) error {
	return d.db.Model(&LegalCancellationJob{}).
		Where("id = ? AND finished_at IS NULL", id).
		Updates(map[string]interface{}{
			"next_attempt_at": gorm.Expr("CASE WHEN status = ? THEN ? ELSE next_attempt_at END", status, next),
			"locked_until":    nil,
		}).Error
}

// OldestPendingLegalCancellation returns since when the longest-waiting
// unfinished job has been waiting for the service: jobs waiting for the
// address owner do not count until their staff fallback is due, and jobs
// confirmed without the owner after such a wait count from then on.
func (d *DatabaseHandler) OldestPendingLegalCancellation(now time.Time) (*time.Time, error) {
	var oldest sql.NullTime
	err := d.db.Model(&LegalCancellationJob{}).
		Where("finished_at IS NULL").
		Select(`MIN(CASE
			WHEN status = ? AND customer_notice_sent_at IS NOT NULL AND staff_notice_sent_at IS NOT NULL
				THEN CASE WHEN staff_fallback_sent_at IS NULL AND staff_fallback_at <= ? THEN staff_fallback_at END
			WHEN decided_at IS NOT NULL THEN decided_at
			WHEN status <> ? AND staff_fallback_at IS NOT NULL THEN staff_fallback_at
			ELSE created_at END)`, jobAwaitingConfirmation, now, jobAwaitingConfirmation).
		Scan(&oldest).Error
	if err != nil || !oldest.Valid {
		return nil, err
	}
	return &oldest.Time, nil
}

// FindLegalCancellationByToken returns the job of an unexpired token, nil
// for unknown and expired ones.
func (d *DatabaseHandler) FindLegalCancellationByToken(hash string, now time.Time) (*LegalCancellationJob, error) {
	var jobs []LegalCancellationJob
	err := d.quiet().Where("token_hash = ? AND token_expires_at > ?", hash, now).Limit(1).Find(&jobs).Error
	if err != nil || len(jobs) == 0 {
		return nil, err
	}
	return &jobs[0], nil
}

// DecideLegalCancellation stores the owner's decision once and makes the
// job due at once.
func (d *DatabaseHandler) DecideLegalCancellation(hash, status, selected string, now time.Time) (bool, error) {
	update := d.quiet().Model(&LegalCancellationJob{}).
		Where("token_hash = ? AND token_expires_at > ? AND status = ? AND finished_at IS NULL", hash, now, jobAwaitingConfirmation).
		Updates(map[string]interface{}{
			"status":          status,
			"selected":        selected,
			"decided_at":      now,
			"next_attempt_at": now,
			"attempt_count":   0,
		})
	return update.RowsAffected == 1, update.Error
}

func (d *DatabaseHandler) SaveFeedback(f *Feedback) error {
	// Try to load the most recent feedback and compare. If identical, skip.
	var last Feedback
	// created_at is not indexed; CockroachDB's unique_rowid ids are time
	// ordered. The quiet session keeps the submission out of SQL logs.
	res := d.quiet().Last(&last)
	if res.Error == nil {
		if last.Feedback == f.Feedback && last.AdditionalInformations == f.AdditionalInformations {
			f.ID = last.ID
			slog.Debug("detected duplicate feedback; skipping save")
			return ErrDuplicateFeedback
		}
	} else if !errors.Is(res.Error, gorm.ErrRecordNotFound) {
		return res.Error
	}

	res = d.quiet().Create(f)
	if res.Error != nil {
		return res.Error
	}

	slog.Debug(fmt.Sprintf("Inserted feedback with id %d", f.ID))
	return nil
}

func (d *DatabaseHandler) dsnString() string {
	v := os.Getenv("COCKROACH_CONNECTION")
	if v == "" {
		panic("COCKROACH_CONNECTION is not set")
	}
	return v
}
