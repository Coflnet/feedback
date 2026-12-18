package main

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/mail"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

const (
	testInbox    = "legal@example.com"
	testCustomer = "jane@example.com"
)

type smtpTransaction struct {
	rcpts []string
	data  string
}

// fakeSMTPServer speaks just enough SMTP with STARTTLS to record transactions.
type fakeSMTPServer struct {
	listener net.Listener
	cert     tls.Certificate
	pool     *x509.CertPool

	mu       sync.Mutex
	refused  map[string]bool
	received []smtpTransaction
}

func newFakeSMTPServer(t *testing.T) *fakeSMTPServer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &fakeSMTPServer{
		listener: listener,
		cert:     tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		pool:     pool,
		refused:  map[string]bool{},
	}
	t.Cleanup(func() { _ = listener.Close() })
	go server.accept()
	return server
}

func (s *fakeSMTPServer) accept() {
	for {
		connection, err := s.listener.Accept()
		if err != nil {
			return
		}
		go s.serve(connection)
	}
}

func (s *fakeSMTPServer) refuse(address string, refuse bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refused[address] = refuse
}

func (s *fakeSMTPServer) transactions() []smtpTransaction {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]smtpTransaction(nil), s.received...)
}

func (s *fakeSMTPServer) isRefused(address string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refused[address]
}

func (s *fakeSMTPServer) serve(connection net.Conn) {
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(10 * time.Second))
	reader := bufio.NewReader(connection)
	writer := connection
	reply := func(text string) { fmt.Fprintf(writer, "%s\r\n", text) }
	reply("220 fake ready")
	var current smtpTransaction
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		command := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(command, "EHLO"):
			if _, isTLS := connection.(*tls.Conn); isTLS {
				reply("250 fake")
			} else {
				reply("250-fake\r\n250 STARTTLS")
			}
		case command == "STARTTLS":
			reply("220 go ahead")
			tlsConn := tls.Server(connection, &tls.Config{Certificates: []tls.Certificate{s.cert}})
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			connection, writer, reader = tlsConn, tlsConn, bufio.NewReader(tlsConn)
		case strings.HasPrefix(command, "MAIL FROM"):
			current = smtpTransaction{}
			reply("250 ok")
		case strings.HasPrefix(command, "RCPT TO"):
			address := strings.Trim(strings.TrimSpace(line[len("RCPT TO:"):]), "<>")
			if s.isRefused(address) {
				reply("550 5.1.1 <" + address + "> mailbox unavailable")
				continue
			}
			current.rcpts = append(current.rcpts, address)
			reply("250 ok")
		case command == "DATA":
			reply("354 go")
			body, err := textproto.NewReader(reader).ReadDotBytes()
			if err != nil {
				return
			}
			current.data = string(body)
			s.mu.Lock()
			s.received = append(s.received, current)
			s.mu.Unlock()
			reply("250 queued")
		case command == "QUIT":
			reply("221 bye")
			return
		default:
			reply("250 ok")
		}
	}
}

func (s *fakeSMTPServer) mailer(t *testing.T) *SMTPReceiptMailer {
	t.Helper()
	host, portText, _ := net.SplitHostPort(s.listener.Addr().String())
	var port int
	fmt.Sscanf(portText, "%d", &port)
	config := SMTPConfig{Host: host, Port: port, From: mail.Address{Address: "noreply@coflnet.com"}}
	mailer := NewSMTPReceiptMailer(config, mail.Address{Address: testInbox})
	mailer.rootCAs = s.pool
	return mailer
}

func newTestAction() *LegalAction {
	return &LegalAction{
		Reference:          "LA-test",
		ReceivedAt:         time.Date(2026, 7, 27, 12, 0, 0, 0, time.UTC),
		Action:             "cancellation",
		Language:           "en",
		Name:               "Jane Doe",
		Email:              testCustomer,
		ContractIdentifier: "Order 123",
		Declaration:        "I hereby terminate the contract.",
	}
}

func newTestStore(action *LegalAction) *memoryOutboxStore {
	return &memoryOutboxStore{
		action: action,
		job:    LegalReceiptOutbox{ID: 1, LegalActionReference: action.Reference},
	}
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buffer, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buffer
}

func TestRefusedCustomerAddressStillDeliversStaffCopyOnce(t *testing.T) {
	server := newFakeSMTPServer(t)
	server.refuse(testCustomer, true)
	action := newTestAction()
	store := newTestStore(action)
	worker := NewLegalReceiptWorker(store, server.mailer(t))
	now := time.Date(2026, 7, 27, 12, 0, 0, 0, time.UTC)
	logs := captureLogs(t)

	worker.ProcessOnce(now)

	transactions := server.transactions()
	if len(transactions) != 1 || strings.Join(transactions[0].rcpts, ",") != testInbox {
		t.Fatalf("staff copy was not delivered alone to the inbox: %#v", transactions)
	}
	staff := transactions[0].data
	for _, want := range []string{
		"To: <" + testInbox + ">",
		"Reply-To: <" + testCustomer + ">",
		"Message-ID: <LA-test-staff@coflnet.com>",
		"Subject: Coflnet legal action LA-test: cancellation",
	} {
		if !strings.Contains(staff, want) {
			t.Fatalf("staff copy lacks %q:\n%s", want, staff)
		}
	}
	if strings.Contains(staff, "Cc:") || !strings.Contains(staff, "I hereby terminate the contract.") {
		t.Fatalf("staff copy has wrong headers or body:\n%s", staff)
	}
	if store.job.StaffSentAt == nil || store.sent || store.retries != 1 {
		t.Fatalf("expected staff marked, receipt pending retry: %#v retries=%d", store.job, store.retries)
	}
	if strings.Contains(logs.String(), testCustomer) || strings.Contains(logs.String(), "Jane") {
		t.Fatalf("failure log leaks personal data: %s", logs.String())
	}
	if !strings.Contains(logs.String(), "smtp_code=550") || !strings.Contains(logs.String(), "copy=receipt") {
		t.Fatalf("failure log lacks code or copy: %s", logs.String())
	}

	server.refuse(testCustomer, false)
	worker.ProcessOnce(store.nextAttempt)

	transactions = server.transactions()
	if len(transactions) != 2 || strings.Join(transactions[1].rcpts, ",") != testCustomer {
		t.Fatalf("retry must send only the customer receipt: %#v", transactions)
	}
	receipt := transactions[1].data
	if !strings.Contains(receipt, "To: <"+testCustomer+">") ||
		!strings.Contains(receipt, "Reply-To: <"+testInbox+">") ||
		strings.Contains(receipt, "Cc:") ||
		!strings.Contains(receipt, "Message-ID: <LA-test-receipt@coflnet.com>") {
		t.Fatalf("customer receipt has wrong headers:\n%s", receipt)
	}
	if !store.sent || store.staffMarks != 1 {
		t.Fatalf("job not completed or staff marked again: sent=%v marks=%d", store.sent, store.staffMarks)
	}
}

type scriptedMailer struct {
	staffErr, receiptErr error
	staffSends           int
	receiptSends         int
}

func (m *scriptedMailer) SendStaffCopy(*LegalAction) error {
	m.staffSends++
	return m.staffErr
}

func (m *scriptedMailer) SendReceipt(*LegalAction) error {
	m.receiptSends++
	return m.receiptErr
}

func TestStaffCopyFailureCountsWithoutPagingAndSkipsReceipt(t *testing.T) {
	action := newTestAction()
	store := newTestStore(action)
	mailer := &scriptedMailer{staffErr: &textproto.Error{Code: 451, Msg: "jane@example.com busy"}}
	worker := NewLegalReceiptWorker(store, mailer)
	errorsBefore := counterValue(errorsCounter)
	staffBefore := counterValue(legalDeliveryFailures.WithLabelValues("staff"))
	receiptBefore := counterValue(legalDeliveryFailures.WithLabelValues("receipt"))
	logs := captureLogs(t)

	worker.ProcessOnce(time.Now().UTC())

	if mailer.receiptSends != 0 || store.retries != 1 || store.job.StaffSentAt != nil {
		t.Fatalf("staff failure must retry without sending the receipt: %#v", store)
	}
	if got := counterValue(errorsCounter) - errorsBefore; got != 0 {
		t.Fatalf("staff failure must not increment feedback_errors, delta %v", got)
	}
	if got := counterValue(legalDeliveryFailures.WithLabelValues("staff")) - staffBefore; got != 1 {
		t.Fatalf("staff failure delta = %v, want 1", got)
	}
	if got := counterValue(legalDeliveryFailures.WithLabelValues("receipt")) - receiptBefore; got != 0 {
		t.Fatalf("receipt failure delta = %v, want 0", got)
	}
	if strings.Contains(logs.String(), "jane@example.com") || !strings.Contains(logs.String(), "smtp_code=451") {
		t.Fatalf("unexpected log content: %s", logs.String())
	}
}

func TestReceiptFailureDoesNotPage(t *testing.T) {
	action := newTestAction()
	store := newTestStore(action)
	mailer := &scriptedMailer{receiptErr: fmt.Errorf("dial jane@example.com failed")}
	worker := NewLegalReceiptWorker(store, mailer)
	errorsBefore := counterValue(errorsCounter)
	staffBefore := counterValue(legalDeliveryFailures.WithLabelValues("staff"))
	receiptBefore := counterValue(legalDeliveryFailures.WithLabelValues("receipt"))
	logs := captureLogs(t)

	worker.ProcessOnce(time.Now().UTC())

	if got := counterValue(errorsCounter) - errorsBefore; got != 0 {
		t.Fatalf("receipt failure must not increment feedback_errors, delta %v", got)
	}
	if got := counterValue(legalDeliveryFailures.WithLabelValues("receipt")) - receiptBefore; got != 1 {
		t.Fatalf("receipt failure delta = %v, want 1", got)
	}
	if got := counterValue(legalDeliveryFailures.WithLabelValues("staff")) - staffBefore; got != 0 {
		t.Fatalf("staff failure delta = %v, want 0", got)
	}
	if strings.Contains(logs.String(), "jane@example.com") || !strings.Contains(logs.String(), "kind=other") {
		t.Fatalf("unexpected log content: %s", logs.String())
	}
	if store.job.StaffSentAt == nil || store.retries != 1 {
		t.Fatalf("staff should be marked and receipt retried: %#v", store)
	}
}

func TestAlreadyMarkedStaffCopyIsNotResent(t *testing.T) {
	action := newTestAction()
	store := newTestStore(action)
	marked := time.Now().UTC()
	store.job.StaffSentAt = &marked
	mailer := &scriptedMailer{}

	NewLegalReceiptWorker(store, mailer).ProcessOnce(time.Now().UTC())

	if mailer.staffSends != 0 || mailer.receiptSends != 1 || !store.sent {
		t.Fatalf("staff=%d receipt=%d sent=%v", mailer.staffSends, mailer.receiptSends, store.sent)
	}
}

func TestAlreadySentRowsAreNeverRedelivered(t *testing.T) {
	action := newTestAction()
	store := newTestStore(action)
	store.sent = true
	mailer := &scriptedMailer{}

	NewLegalReceiptWorker(store, mailer).ProcessOnce(time.Now().UTC())

	if mailer.staffSends != 0 || mailer.receiptSends != 0 {
		t.Fatalf("sent row was redelivered: staff=%d receipt=%d", mailer.staffSends, mailer.receiptSends)
	}
}

func TestLogsDoNotContainReference(t *testing.T) {
	store := newTestStore(newTestAction())
	mailer := &scriptedMailer{staffErr: errors.New("boom")}
	logs := captureLogs(t)

	NewLegalReceiptWorker(store, mailer).ProcessOnce(time.Now().UTC())

	if strings.Contains(logs.String(), "LA-test") || !strings.Contains(logs.String(), "outbox_id=1") ||
		!strings.Contains(logs.String(), "attempt=") {
		t.Fatalf("unexpected log fields: %s", logs.String())
	}
}

type fakePendingStore struct {
	staff, receipt *time.Time
	err            error
}

func (f *fakePendingStore) OldestPendingLegalDeliveries() (*time.Time, *time.Time, error) {
	return f.staff, f.receipt, f.err
}

func TestPendingGaugeReportsAgeZeroAndKeepsValueOnError(t *testing.T) {
	now := time.Date(2026, 7, 27, 12, 0, 0, 0, time.UTC)
	staffAge := now.Add(-90 * time.Second)
	receiptAge := now.Add(-time.Hour)
	store := &fakePendingStore{staff: &staffAge, receipt: &receiptAge}
	staffGauge := legalDeliveryOldestPending.WithLabelValues("staff")
	receiptGauge := legalDeliveryOldestPending.WithLabelValues("receipt")

	UpdatePendingGauge(store, now)
	if got := gaugeValue(staffGauge); got != 90 {
		t.Fatalf("staff gauge = %v, want 90", got)
	}
	if got := gaugeValue(receiptGauge); got != 3600 {
		t.Fatalf("receipt gauge = %v, want 3600", got)
	}

	logs := captureLogs(t)
	store.err = errors.New("db down for jane@example.com")
	store.staff, store.receipt = nil, nil
	UpdatePendingGauge(store, now)
	if gaugeValue(staffGauge) != 90 || gaugeValue(receiptGauge) != 3600 {
		t.Fatal("gauge changed after a query error")
	}
	if strings.Contains(logs.String(), "jane@example.com") {
		t.Fatalf("log leaks error text: %s", logs.String())
	}

	store.err = nil
	UpdatePendingGauge(store, now)
	if gaugeValue(staffGauge) != 0 || gaugeValue(receiptGauge) != 0 {
		t.Fatal("gauge not reset when nothing is pending")
	}
}

func gaugeValue(g prometheus.Gauge) float64 {
	var m dto.Metric
	if err := g.Write(&m); err != nil {
		panic(err)
	}
	return m.Gauge.GetValue()
}

func TestEmailBodyUsesOnlyCRLFLineEndings(t *testing.T) {
	action := newTestAction()
	action.TerminationType = "extraordinary"
	action.Reason = "a\r\nb\rc"
	message := receiptEmail(
		mail.Address{Address: "noreply@coflnet.com"},
		mail.Address{Address: testInbox},
		action,
	)
	if !strings.Contains(message, "a\r\n  | b\r\n  | c") {
		t.Fatalf("line breaks not normalised: %q", message)
	}
	stripped := strings.ReplaceAll(message, "\r\n", "")
	if strings.ContainsAny(stripped, "\r\n") {
		t.Fatalf("message contains bare CR or LF: %q", message)
	}
}
