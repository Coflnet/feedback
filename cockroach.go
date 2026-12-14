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
	Feedback           string      `json:"feedback"`
	Data               interface{} `json:"data"`
	User               string      `json:"user"`
	Context            string      `json:"context"`
	FeedbackName       string      `json:"feedbackName"`
	LegacyFeedbackName string      `json:"fedbackName"`
	Timestamp          time.Time   `json:"timestamp"`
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
			Order("next_attempt_at, id").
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
			Order("next_attempt_at, id").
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
	return d.db.Transaction(func(tx *gorm.DB) error {
		var outbox LegalReceiptOutbox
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
// cancellation in the transaction that accepts it; withdrawals get none.
func queueLegalCancellation(tx *gorm.DB, action *LegalAction) error {
	if action.Action != "cancellation" {
		return nil
	}
	return tx.Create(&LegalCancellationJob{
		LegalActionReference: action.Reference,
		Status:               jobPending,
		CreatedAt:            action.ReceivedAt,
		NextAttemptAt:        action.ReceivedAt,
	}).Error
}

// ClaimLegalCancellationJobs leases unfinished due jobs whose customer
// receipt was already delivered, so the customer gets the receipt first.
func (d *DatabaseHandler) ClaimLegalCancellationJobs(now time.Time, lease time.Duration, limit int) ([]LegalCancellationJob, error) {
	var jobs []LegalCancellationJob
	err := d.quiet().Transaction(func(tx *gorm.DB) error {
		sentReceipts := tx.Model(&LegalReceiptOutbox{}).
			Select("legal_action_reference").
			Where("sent_at IS NOT NULL")
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("finished_at IS NULL AND next_attempt_at <= ? AND (locked_until IS NULL OR locked_until < ?)", now, now).
			Where("legal_action_reference IN (?)", sentReceipts).
			Order("next_attempt_at, id").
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
// false means another worker or the API moved it first.
func (d *DatabaseHandler) TransitionLegalCancellation(id uint64, from string, change cancellationChange) (bool, error) {
	update := d.quiet().Model(&LegalCancellationJob{}).
		Where("id = ? AND status = ? AND finished_at IS NULL", id, from).
		Updates(transitionColumns(change))
	return update.RowsAffected == 1, update.Error
}

func transitionColumns(change cancellationChange) map[string]interface{} {
	columns := map[string]interface{}{"status": change.Status}
	optional := map[string]interface{}{
		"contracts": change.Contracts, "result": change.Result,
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
	if change.FinishedAt != nil {
		columns["locked_until"] = nil
	}
	return columns
}

func (d *DatabaseHandler) SaveLegalCancellationProgress(id uint64, status, result string) error {
	return d.quiet().Model(&LegalCancellationJob{}).
		Where("id = ? AND status = ? AND completed_at IS NULL", id, status).
		Update("result", result).Error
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
// address owner do not count until their staff fallback is due.
func (d *DatabaseHandler) OldestPendingLegalCancellation(now time.Time) (*time.Time, error) {
	var oldest sql.NullTime
	err := d.db.Model(&LegalCancellationJob{}).
		Where("finished_at IS NULL").
		Select(`MIN(CASE
			WHEN status = ? AND customer_notice_sent_at IS NOT NULL AND staff_notice_sent_at IS NOT NULL
				THEN CASE WHEN staff_fallback_sent_at IS NULL AND staff_fallback_at <= ? THEN staff_fallback_at END
			WHEN decided_at IS NOT NULL THEN decided_at
			ELSE created_at END)`, jobAwaitingConfirmation, now).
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
	res := d.db.Order("created_at desc").First(&last)
	if res.Error == nil {
		if last.Feedback == f.Feedback && last.AdditionalInformations == f.AdditionalInformations {
			f.ID = last.ID
			slog.Debug("detected duplicate feedback; skipping save")
			return ErrDuplicateFeedback
		}
	} else if !errors.Is(res.Error, gorm.ErrRecordNotFound) {
		return res.Error
	}

	res = d.db.Create(f)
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
