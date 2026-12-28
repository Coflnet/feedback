package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// legalDeliveryFailures counts failed SMTP deliveries of legal action mails,
// by copy ("staff" or "receipt").
var legalDeliveryFailures = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "legal_delivery_failures_total",
	Help: "failed SMTP deliveries of legal action emails, by copy",
}, []string{"copy"})

// legalDeliveryOldestPending is the age in seconds of the oldest outbox row
// whose copy is undelivered, 0 when none.
var legalDeliveryOldestPending = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "legal_delivery_oldest_pending_seconds",
	Help: "age of the oldest undelivered legal action email, by copy",
}, []string{"copy"})

func init() {
	for _, copyName := range []string{copyStaff, copyReceipt} {
		legalDeliveryFailures.WithLabelValues(copyName)
		legalDeliveryOldestPending.WithLabelValues(copyName)
	}
}

const (
	copyStaff   = "staff"
	copyReceipt = "receipt"

	pendingGaugePoll = time.Minute
)

// Two sequential SMTP attempts (each at most 10 s dial + 30 s deadline) must
// fit in receiptLease.
const (
	receiptBatchSize = 1 // Keep the lease longer than the maximum SMTP attempt.
	receiptLease     = 2 * time.Minute
	receiptPoll      = 5 * time.Second
	receiptPurgePoll = 24 * time.Hour
	// outboxDrainLimit bounds the jobs one poll of a mail worker handles.
	outboxDrainLimit = 50
)

// An address receives at most receiptsPerAddress receipts per window; later
// ones are postponed, so the form cannot be used to flood a mailbox.
const (
	receiptsPerAddress    = 5
	receiptThrottleWindow = 24 * time.Hour
)

type LegalReceiptOutbox struct {
	ID                   uint64       `gorm:"primaryKey;autoIncrement"`
	LegalActionReference string       `gorm:"not null;size:35;unique"`
	LegalAction          *LegalAction `gorm:"foreignKey:LegalActionReference;references:Reference;constraint:OnUpdate:CASCADE,OnDelete:RESTRICT"`
	CreatedAt            time.Time    `gorm:"not null"`
	NextAttemptAt        time.Time    `gorm:"not null;index"`
	LockedUntil          *time.Time   `gorm:"index"`
	AttemptCount         int          `gorm:"not null;default:0"`
	SentAt               *time.Time   `gorm:"index"`
	// StaffSentAt is set once the copy for the legal inbox was delivered, so
	// retries of the customer receipt never resend it. SentAt means the
	// customer receipt was delivered and the job is complete.
	StaffSentAt *time.Time
}

type LegalReceiptOutboxStore interface {
	ClaimLegalReceiptOutbox(time.Time, time.Duration, int) ([]LegalReceiptOutbox, error)
	LoadLegalAction(string) (*LegalAction, error)
	MarkLegalStaffCopySent(uint64, time.Time) error
	MarkLegalReceiptSent(uint64, time.Time) error
	RetryLegalReceipt(uint64, time.Time) error
	// CountReceiptsSentSince counts delivered receipts to the mailbox of an
	// address, ignoring case and a "+tag".
	CountReceiptsSentSince(email string, since time.Time) (int64, error)
	PurgeExpiredLegalActions(time.Time) (int64, error)
}

type ReceiptMailer interface {
	SendStaffCopy(*LegalAction) error
	SendReceipt(*LegalAction) error
}

type SMTPConfig struct {
	Host     string
	Port     int
	User     string
	Password string
	From     mail.Address
}

func SMTPConfigFromEnv() (SMTPConfig, bool) {
	if strings.TrimSpace(os.Getenv("SMTP_DPA_VERIFIED")) != "true" {
		return SMTPConfig{}, false
	}
	host := strings.TrimSpace(os.Getenv("SMTP_HOST"))
	port, err := strconv.Atoi(strings.TrimSpace(os.Getenv("SMTP_PORT")))
	user := strings.TrimSpace(os.Getenv("SMTP_USER"))
	password := os.Getenv("SMTP_PASSWORD")
	from, fromErr := mail.ParseAddress(strings.TrimSpace(os.Getenv("SMTP_FROM")))
	if host == "" || err != nil || port < 1 || port > 65535 ||
		user == "" || fromErr != nil || from.Address == "" {
		return SMTPConfig{}, false
	}
	return SMTPConfig{
		Host:     host,
		Port:     port,
		User:     user,
		Password: password,
		From:     *from,
	}, true
}

func LegalActionInboxFromEnv() (mail.Address, bool) {
	inbox, err := mail.ParseAddress(strings.TrimSpace(os.Getenv("LEGAL_ACTION_INBOX")))
	if err != nil || inbox.Address == "" {
		return mail.Address{}, false
	}
	return *inbox, true
}

func LegalActionRetentionFromEnv() (int, bool) {
	value := strings.TrimSpace(os.Getenv("LEGAL_ACTION_RETENTION_YEARS"))
	if value == "" {
		return 6, true
	}
	years, err := strconv.Atoi(value)
	if err != nil || years != 6 {
		return 0, false
	}
	return years, true
}

type SMTPReceiptMailer struct {
	config SMTPConfig
	inbox  mail.Address
	// rootCAs overrides the system roots; only set by tests.
	rootCAs *x509.CertPool
}

func NewSMTPReceiptMailer(config SMTPConfig, inbox mail.Address) *SMTPReceiptMailer {
	return &SMTPReceiptMailer{config: config, inbox: inbox}
}

// SendStaffCopy delivers the receipt text to the legal inbox in its own SMTP
// transaction, so a refused customer address can never block it.
func (m *SMTPReceiptMailer) SendStaffCopy(action *LegalAction) error {
	return m.send(
		[]string{m.inbox.Address},
		staffCopyEmail(m.config.From, m.inbox, action),
	)
}

// SendReceipt delivers the receipt to the customer only.
func (m *SMTPReceiptMailer) SendReceipt(action *LegalAction) error {
	return m.send(
		[]string{action.Email},
		receiptEmail(m.config.From, m.inbox, action),
	)
}

func (m *SMTPReceiptMailer) send(recipients []string, message string) error {
	client, err := m.connect()
	if err != nil {
		return err
	}
	defer client.Close()

	if m.config.Password != "" {
		if err := client.Auth(smtp.PlainAuth("", m.config.User, m.config.Password, m.config.Host)); err != nil {
			return err
		}
	}
	if err := client.Mail(m.config.From.Address); err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(recipients))
	for _, recipient := range recipients {
		key := strings.ToLower(strings.TrimSpace(recipient))
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		if err := client.Rcpt(recipient); err != nil {
			return err
		}
	}
	writer, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := io.WriteString(writer, message); err != nil {
		_ = writer.Close()
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	return client.Quit()
}

func (m *SMTPReceiptMailer) connect() (*smtp.Client, error) {
	address := net.JoinHostPort(m.config.Host, strconv.Itoa(m.config.Port))
	tlsConfig := &tls.Config{
		ServerName: m.config.Host,
		MinVersion: tls.VersionTLS12,
		RootCAs:    m.rootCAs,
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if m.config.Port == 465 {
		connection, err := tls.DialWithDialer(dialer, "tcp", address, tlsConfig)
		if err != nil {
			return nil, err
		}
		_ = connection.SetDeadline(time.Now().Add(30 * time.Second))
		return smtp.NewClient(connection, m.config.Host)
	}

	connection, err := dialer.Dial("tcp", address)
	if err != nil {
		return nil, err
	}
	_ = connection.SetDeadline(time.Now().Add(30 * time.Second))
	client, err := smtp.NewClient(connection, m.config.Host)
	if err != nil {
		_ = connection.Close()
		return nil, err
	}
	if supported, _ := client.Extension("STARTTLS"); !supported {
		_ = client.Close()
		return nil, fmt.Errorf("SMTP server does not support STARTTLS")
	}
	if err := client.StartTLS(tlsConfig); err != nil {
		_ = client.Close()
		return nil, err
	}
	return client, nil
}

func receiptEmail(from, replyTo mail.Address, action *LegalAction) string {
	subject := "Coflnet electronic receipt"
	if action.Language == "de" {
		subject = "Coflnet Eingangsbestätigung"
	}
	return legalActionEmail(
		from,
		mail.Address{Address: action.Email},
		mail.Address{},
		replyTo,
		subject,
		action.Reference+"-receipt",
		action,
	)
}

// staffCopyEmail renders the persisted receipt for the legal inbox, with the
// customer as Reply-To so staff can answer directly.
func staffCopyEmail(from, inbox mail.Address, action *LegalAction) string {
	subject := fmt.Sprintf("Coflnet legal action %s: %s", action.Reference, action.Action)
	return legalActionEmail(
		from,
		inbox,
		mail.Address{},
		mail.Address{Address: action.Email},
		subject,
		action.Reference+"-staff",
		action,
	)
}

func legalActionEmail(from, to, cc, replyTo mail.Address, subject, messageID string, action *LegalAction) string {
	return plainTextEmail(from, to, cc, replyTo, subject, messageID, action.receipt())
}

// plainTextEmail renders a minimal RFC 5322 message with a UTF-8 plain-text
// body. Shared by every outbound mailer so header formatting stays identical
// across delivery paths.
func plainTextEmail(from, to, cc, replyTo mail.Address, subject, messageID, body string) string {
	headers := []string{
		"From: " + from.String(),
		"To: " + to.String(),
	}
	if cc.Address != "" {
		headers = append(headers, "Cc: "+cc.String())
	}
	if replyTo.Address != "" {
		headers = append(headers, "Reply-To: "+replyTo.String())
	}
	headers = append(headers,
		"Date: "+time.Now().UTC().Format(time.RFC1123Z),
		"Message-ID: <"+messageID+"@coflnet.com>",
		"Subject: "+mime.QEncoding.Encode("utf-8", subject),
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=UTF-8",
		"Content-Transfer-Encoding: 8bit",
	)
	normalizedBody := normalizeLineBreaks(body)
	return strings.Join(headers, "\r\n") + "\r\n\r\n" + normalizedBody + "\r\n"
}

// normalizeLineBreaks converts CRLF, lone CR and LF to CRLF. Browsers submit
// textarea breaks as CRLF, which would otherwise become "\r\r\n".
func normalizeLineBreaks(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return strings.ReplaceAll(text, "\n", "\r\n")
}

// PendingDeliveryStore reports the creation time of the oldest outbox row per
// undelivered copy; nil means none is pending.
type PendingDeliveryStore interface {
	OldestPendingLegalDeliveries() (staff, receipt *time.Time, err error)
}

// RunPendingGauge keeps legal_delivery_oldest_pending_seconds current. It
// does not depend on SMTP being configured.
func RunPendingGauge(ctx context.Context, store PendingDeliveryStore) {
	ticker := time.NewTicker(pendingGaugePoll)
	defer ticker.Stop()
	UpdatePendingGauge(store, time.Now().UTC())
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			UpdatePendingGauge(store, now.UTC())
		}
	}
}

func UpdatePendingGauge(store PendingDeliveryStore, now time.Time) {
	staff, receipt, err := store.OldestPendingLegalDeliveries()
	if err != nil {
		slog.Error("querying oldest pending legal deliveries failed")
		return
	}
	legalDeliveryOldestPending.WithLabelValues(copyStaff).Set(ageSeconds(staff, now))
	legalDeliveryOldestPending.WithLabelValues(copyReceipt).Set(ageSeconds(receipt, now))
}

func ageSeconds(createdAt *time.Time, now time.Time) float64 {
	if createdAt == nil {
		return 0
	}
	return max(0, now.Sub(*createdAt).Seconds())
}

type LegalReceiptWorker struct {
	store  LegalReceiptOutboxStore
	mailer ReceiptMailer
}

func NewLegalReceiptWorker(store LegalReceiptOutboxStore, mailer ReceiptMailer) *LegalReceiptWorker {
	return &LegalReceiptWorker{store: store, mailer: mailer}
}

func (w *LegalReceiptWorker) Run(ctx context.Context) {
	receiptTicker := time.NewTicker(receiptPoll)
	defer receiptTicker.Stop()
	w.ProcessOnce(time.Now().UTC())
	for {
		select {
		case <-ctx.Done():
			return
		case <-receiptTicker.C:
			// The ticker buffers a tick during a long drain; its time would
			// already have used up the lease.
			w.ProcessOnce(time.Now().UTC())
		}
	}
}

// ProcessOnce handles due jobs until none is left or the tick's limit is hit.
func (w *LegalReceiptWorker) ProcessOnce(now time.Time) {
	drainOutbox(now, w.processNext)
}

// drainOutbox calls next with the current time, so that every claim gets a
// full lease, until it reports that nothing was claimed.
func drainOutbox(now time.Time, next func(time.Time) bool) {
	started := time.Now()
	for range outboxDrainLimit {
		if !next(now.Add(time.Since(started))) {
			return
		}
	}
}

func (w *LegalReceiptWorker) processNext(now time.Time) bool {
	jobs, err := w.store.ClaimLegalReceiptOutbox(now, receiptLease, receiptBatchSize)
	if err != nil {
		slog.Error("claiming legal receipt outbox failed")
		return false
	}
	for _, job := range jobs {
		w.processJob(now, job)
	}
	return len(jobs) > 0
}

// processJob delivers the staff copy first, then the customer receipt. A
// failed staff copy schedules a retry without attempting the receipt.
func (w *LegalReceiptWorker) processJob(now time.Time, job LegalReceiptOutbox) {
	action, err := w.store.LoadLegalAction(job.LegalActionReference)
	if err != nil {
		slog.Error("loading legal action failed", "outbox_id", job.ID)
		w.scheduleRetry(now, job)
		return
	}
	if job.StaffSentAt == nil && !w.deliverStaffCopy(job, action) {
		w.scheduleRetry(now, job)
		return
	}
	if w.receiptThrottled(now, job, action) {
		w.scheduleRetry(now, job)
		return
	}
	if err := w.mailer.SendReceipt(action); err != nil {
		w.recordFailure(job, copyReceipt, err)
		w.scheduleRetry(now, job)
		return
	}
	if err := w.store.MarkLegalReceiptSent(job.ID, time.Now().UTC()); err != nil {
		slog.Error("marking legal receipt sent failed", "outbox_id", job.ID)
	}
}

// receiptThrottled reports whether the address already got its share of
// receipts. A failing count sends the receipt anyway.
func (w *LegalReceiptWorker) receiptThrottled(now time.Time, job LegalReceiptOutbox, action *LegalAction) bool {
	sent, err := w.store.CountReceiptsSentSince(action.Email, now.Add(-receiptThrottleWindow))
	if err != nil {
		slog.Error("counting sent legal receipts failed", "outbox_id", job.ID)
		return false
	}
	if sent < receiptsPerAddress {
		return false
	}
	slog.Info("legal receipt postponed: address limit reached", "outbox_id", job.ID)
	return true
}

func (w *LegalReceiptWorker) deliverStaffCopy(job LegalReceiptOutbox, action *LegalAction) bool {
	if err := w.mailer.SendStaffCopy(action); err != nil {
		w.recordFailure(job, copyStaff, err)
		return false
	}
	// Delivery is at least once: if marking keeps failing while the receipt
	// keeps failing, the staff copy is resent on every retry (bounded by the
	// backoff). A duplicate is acceptable, a missed staff copy is not.
	if err := w.store.MarkLegalStaffCopySent(job.ID, time.Now().UTC()); err != nil {
		slog.Error("marking legal staff copy sent failed", "outbox_id", job.ID)
	}
	return true
}

func (w *LegalReceiptWorker) scheduleRetry(now time.Time, job LegalReceiptOutbox) {
	next := now.Add(receiptRetryDelay(job.AttemptCount))
	if err := w.store.RetryLegalReceipt(job.ID, next); err != nil {
		slog.Error("scheduling legal receipt retry failed", "outbox_id", job.ID)
	}
}

// recordFailure counts and logs a failed delivery without personal data: the
// SMTP error text is never logged because servers echo addresses in replies.
// This counter does not page; the oldest-pending gauge covers stuck jobs.
func (w *LegalReceiptWorker) recordFailure(job LegalReceiptOutbox, copyName string, err error) {
	legalDeliveryFailures.WithLabelValues(copyName).Inc()
	attrs := []any{
		"outbox_id", job.ID,
		"copy", copyName,
		"attempt", job.AttemptCount,
	}
	slog.Error("legal action email delivery failed", append(attrs, smtpErrorAttr(err))...)
}

func smtpErrorAttr(err error) any {
	var protocolErr *textproto.Error
	if errors.As(err, &protocolErr) {
		return slog.Int("smtp_code", protocolErr.Code)
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return slog.String("kind", "connection")
	}
	return slog.String("kind", "other")
}

func (w *LegalReceiptWorker) RunPurger(ctx context.Context) {
	ticker := time.NewTicker(receiptPurgePoll)
	defer ticker.Stop()
	w.PurgeOnce(time.Now().UTC())
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			w.PurgeOnce(now.UTC())
		}
	}
}

func (w *LegalReceiptWorker) PurgeOnce(now time.Time) {
	deleted, err := w.store.PurgeExpiredLegalActions(now)
	if err != nil {
		slog.Error("purging expired legal actions failed")
		return
	}
	if deleted > 0 {
		slog.Info("purged expired legal actions", "count", deleted)
	}
}

func receiptRetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > 7 {
		attempt = 7
	}
	return time.Minute * time.Duration(1<<(attempt-1))
}
