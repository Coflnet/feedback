package main

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var cancellationNow = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

// fakeSource is one payment backend holding the listed contracts.
type fakeSource struct {
	coverage    lookupCoverage
	contracts   []Contract
	findErr     error
	refreshErr  error
	cancelErrs  map[string]error
	finds       []string
	cancelCalls []string
	// cancelEndsAt is the end date the backend reports after a cancellation.
	cancelEndsAt time.Time
	// staleAfterCancel keeps reporting a cancelled contract as renewing.
	staleAfterCancel bool
	// cancelThenFail applies the cancel and still returns the error, like a
	// response lost after Payments cancelled.
	cancelThenFail bool
	// paymentIDs by contract external id; onPaymentIDs runs before the answer.
	paymentIDs     map[string][]string
	paymentIDsErr  error
	paymentIDCalls int
	onPaymentIDs   func()
	// onCancel runs before the cancel takes effect.
	onCancel func()
}

func newFakeSource(contracts ...Contract) *fakeSource {
	return &fakeSource{contracts: contracts, cancelErrs: map[string]error{}, cancelEndsAt: cancellationNow.Add(20 * 24 * time.Hour)}
}

func (s *fakeSource) Name() string { return "fake" }

func (s *fakeSource) Coverage() lookupCoverage { return s.coverage }

func (s *fakeSource) FindContracts(_ context.Context, email string) ([]Contract, error) {
	s.finds = append(s.finds, email)
	if s.findErr != nil {
		return nil, s.findErr
	}
	return append([]Contract(nil), s.contracts...), nil
}

func (s *fakeSource) Refresh(_ context.Context, contract Contract) (Contract, bool, error) {
	if s.refreshErr != nil {
		return contract, false, s.refreshErr
	}
	for _, current := range s.contracts {
		if current.ExternalID == contract.ExternalID {
			return current, true, nil
		}
	}
	return contract, false, nil
}

func (s *fakeSource) Cancel(_ context.Context, contract Contract) error {
	if s.onCancel != nil {
		s.onCancel()
	}
	s.cancelCalls = append(s.cancelCalls, contract.Account+"/"+contract.ExternalID)
	err := s.cancelErrs[contract.ExternalID]
	if err != nil && !s.cancelThenFail {
		return err
	}
	if s.staleAfterCancel {
		return err
	}
	for index := range s.contracts {
		if s.contracts[index].ExternalID == contract.ExternalID {
			endsAt := s.cancelEndsAt
			s.contracts[index].Status = "cancelled"
			s.contracts[index].EndsAt = &endsAt
		}
	}
	return err
}

func (s *fakeSource) PaymentIDs(_ context.Context, contract Contract) ([]string, error) {
	s.paymentIDCalls++
	if s.onPaymentIDs != nil {
		s.onPaymentIDs()
	}
	return s.paymentIDs[contract.ExternalID], s.paymentIDsErr
}

func renewingContract(externalID, provider string) Contract {
	renewsAt := cancellationNow.Add(20 * 24 * time.Hour)
	return Contract{
		Source: "fake", Account: "acct-9137", Service: serviceSkyCofl, ExternalID: externalID, Provider: provider,
		Product: "Premium", PlanID: "plan_" + externalID, Status: "active", RenewsAt: &renewsAt,
		CanResume: provider != "paypal", Country: "AT",
	}
}

// memoryCancellationStore mirrors the conditional updates of the database
// store for the worker and the confirmation API.
type memoryCancellationStore struct {
	mu          sync.Mutex
	action      *LegalAction
	job         LegalCancellationJob
	receiptSent bool
	receiptErr  error
	progressErr error
	schedules   int
	mailMarks   map[string]int
	// onLoad runs before LoadLegalCancellationJob, e.g. to decide meanwhile.
	onLoad func()
	// beforeDecide runs before DecideLegalCancellation.
	beforeDecide func()
	// queuedSince is what QueueMissingWithdrawals was called with.
	queuedSince time.Time
	queueErr    error
	recheckErr  error
	rechecks    int
}

func newCancellationStore(action *LegalAction) *memoryCancellationStore {
	status := jobPending
	if isWithdrawal(action) {
		status = jobWithdrawalPending
	}
	return &memoryCancellationStore{
		action: action,
		job: LegalCancellationJob{ID: 7, LegalActionReference: action.Reference, Status: status,
			CreatedAt: action.ReceivedAt, NextAttemptAt: action.ReceivedAt},
		receiptSent: true,
		mailMarks:   map[string]int{},
	}
}

func (s *memoryCancellationStore) ClaimLegalCancellationJobs(now time.Time, lease time.Duration, _ int) ([]LegalCancellationJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job := &s.job
	if job.FinishedAt != nil || now.Before(job.NextAttemptAt) || (job.LockedUntil != nil && !job.LockedUntil.Before(now)) {
		return nil, nil
	}
	lockedUntil := now.Add(lease)
	job.AttemptCount++
	job.LockedUntil = &lockedUntil
	return []LegalCancellationJob{*job}, nil
}

func (s *memoryCancellationStore) LoadLegalAction(string) (*LegalAction, error) {
	return s.action, nil
}

func (s *memoryCancellationStore) LoadLegalCancellationJob(uint64) (*LegalCancellationJob, error) {
	if s.onLoad != nil {
		s.onLoad()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	job := s.job
	return &job, nil
}

func (s *memoryCancellationStore) TransitionLegalCancellation(_ uint64, from string, change cancellationChange) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	handedOver := change.Selected != "" && s.job.StaffFallbackSentAt != nil
	if s.job.Status != from || s.job.FinishedAt != nil || handedOver {
		return false, nil
	}
	applyChange(&s.job, change)
	if change.FinishedAt != nil {
		s.job.LockedUntil = nil
	}
	return true, nil
}

func (s *memoryCancellationStore) SaveLegalCancellationProgress(_ uint64, status, result string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.progressErr != nil {
		return s.progressErr
	}
	if s.job.Status != status || s.job.CompletedAt != nil {
		return errJobMoved
	}
	s.job.Result = result
	return nil
}

func (s *memoryCancellationStore) SetLegalCancellationToken(_ uint64, hash string, fallbackAt time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job.Status != jobAwaitingConfirmation || s.job.CustomerNoticeSentAt != nil {
		return false, nil
	}
	s.job.TokenHash, s.job.StaffFallbackAt = &hash, &fallbackAt
	return true, nil
}

func (s *memoryCancellationStore) MarkLegalCancellationMailSent(_ uint64, column string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fields := map[string]**time.Time{
		mailStaffNotice: &s.job.StaffNoticeSentAt, mailCustomerNotice: &s.job.CustomerNoticeSentAt,
		mailStaffFallback: &s.job.StaffFallbackSentAt, mailStaffResult: &s.job.StaffResultSentAt,
		mailCustomerResult: &s.job.ResultSentAt,
	}
	if field := fields[column]; *field == nil {
		*field = &at
	}
	s.mailMarks[column]++
	return nil
}

func (s *memoryCancellationStore) FinishLegalCancellation(_ uint64, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job.FinishedAt == nil {
		s.job.FinishedAt = &at
	}
	s.job.LockedUntil = nil
	return nil
}

func (s *memoryCancellationStore) ScheduleLegalCancellation(_ uint64, status string, next time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.schedules++
	if s.job.FinishedAt != nil {
		return nil
	}
	if s.job.Status == status {
		s.job.NextAttemptAt = next
	}
	s.job.LockedUntil = nil
	return nil
}

func (s *memoryCancellationStore) LegalReceiptSent(string) (bool, error) {
	return s.receiptSent, s.receiptErr
}

func (s *memoryCancellationStore) QueueMissingWithdrawals(receivedSince, due time.Time) (int64, error) {
	s.queuedSince = receivedSince
	return 0, s.queueErr
}

func (s *memoryCancellationStore) RecheckAwaitingCancellations(due time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rechecks++
	if s.recheckErr != nil {
		return 0, s.recheckErr
	}
	job := &s.job
	if job.Status != jobAwaitingConfirmation || job.CustomerNoticeSentAt == nil || job.StaffFallbackSentAt != nil || !job.NextAttemptAt.After(due) {
		return 0, nil
	}
	job.NextAttemptAt = due
	return 1, nil
}

func (s *memoryCancellationStore) FindLegalCancellationByToken(hash string, now time.Time) (*LegalCancellationJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job.TokenHash == nil || *s.job.TokenHash != hash || !s.job.TokenExpiresAt.After(now) {
		return nil, nil
	}
	job := s.job
	return &job, nil
}

func (s *memoryCancellationStore) DecideLegalCancellation(hash, status, selected string, now time.Time) (bool, error) {
	if s.beforeDecide != nil {
		s.beforeDecide()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	job := &s.job
	if job.TokenHash == nil || *job.TokenHash != hash || !job.TokenExpiresAt.After(now) ||
		job.Status != jobAwaitingConfirmation || job.FinishedAt != nil {
		return false, nil
	}
	job.Status, job.Selected, job.DecidedAt, job.NextAttemptAt, job.AttemptCount = status, selected, &now, now, 0
	return true, nil
}

func (s *memoryCancellationStore) snapshot() LegalCancellationJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.job
}

type recordingCancellationMailer struct {
	staffErr, customerErr error
	staff, customer       []cancellationEmail
	order                 []string
}

func (m *recordingCancellationMailer) SendCancellationStaff(email cancellationEmail) error {
	m.order = append(m.order, "staff:"+email.MessageID)
	if m.staffErr != nil {
		return m.staffErr
	}
	m.staff = append(m.staff, email)
	return nil
}

func (m *recordingCancellationMailer) SendCancellationCustomer(_ *LegalAction, email cancellationEmail) error {
	m.order = append(m.order, "customer:"+email.MessageID)
	if m.customerErr != nil {
		return m.customerErr
	}
	m.customer = append(m.customer, email)
	return nil
}

func newCancellationAction() *LegalAction {
	action := newTestAction()
	action.Reference = "LA-cancel"
	action.ReceivedAt = cancellationNow.Add(-time.Minute)
	action.TerminationType = "ordinary"
	action.RequestedEnd = "earliest"
	action.ContractIdentifier = "my subscription"
	return action
}

type cancellationHarness struct {
	source  *fakeSource
	store   *memoryCancellationStore
	mailer  *recordingCancellationMailer
	worker  *LegalCancellationWorker
	clock   time.Time
	wakes   int
	handler *cancellationConfirmationHandler
}

func newCancellationHarness(action *LegalAction, source *fakeSource) *cancellationHarness {
	h := &cancellationHarness{
		source: source,
		store:  newCancellationStore(action),
		mailer: &recordingCancellationMailer{},
		clock:  cancellationNow,
	}
	h.worker = NewLegalCancellationWorker(h.store, ContractSources{source}, h.mailer, "https://coflnet.com")
	h.handler = newCancellationConfirmationHandler(h.store, func() { h.wakes++ })
	h.handler.now = func() time.Time { return h.clock }
	return h
}

func (h *cancellationHarness) runAt(at time.Time) {
	h.clock = at
	h.worker.ProcessOnce(context.Background(), at)
}

func (h *cancellationHarness) result(t *testing.T) cancellationResult {
	t.Helper()
	result, err := decodeResult(h.store.snapshot().Result)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

var tokenInLink = regexp.MustCompile(`/cancel-contract/confirm#t=([A-Za-z0-9_-]{43})`)

// token returns the token of the latest confirmation mail.
func (h *cancellationHarness) token(t *testing.T) string {
	t.Helper()
	for index := len(h.mailer.customer) - 1; index >= 0; index-- {
		if match := tokenInLink.FindStringSubmatch(h.mailer.customer[index].Body); match != nil {
			return match[1]
		}
	}
	t.Fatal("no confirmation mail with a token")
	return ""
}

// confirm decides through the API handler like the page does.
func (h *cancellationHarness) confirm(t *testing.T, ids ...string) {
	t.Helper()
	body, _ := json.Marshal(confirmationRequest{Token: h.token(t), ContractIDs: ids})
	if status, reply := callConfirmation(t, h.handler, "/confirm", string(body)); status != 202 {
		t.Fatalf("confirm answered %d %s", status, reply)
	}
}

// awaitConfirmation runs the lookup and checks a confirmation mail was sent.
func (h *cancellationHarness) awaitConfirmation(t *testing.T) {
	t.Helper()
	h.runAt(cancellationNow)
	if job := h.store.snapshot(); job.Status != jobAwaitingConfirmation {
		t.Fatalf("status = %s", job.Status)
	}
}

func TestLookupSendsConfirmationAndCancelsNothing(t *testing.T) {
	h := newCancellationHarness(newCancellationAction(), newFakeSource(renewingContract("sub_1", "stripe")))

	h.awaitConfirmation(t)

	job := h.store.snapshot()
	if len(h.source.cancelCalls) != 0 {
		t.Fatalf("cancelled before confirmation: %v", h.source.cancelCalls)
	}
	if strings.Join(h.mailer.order, ",") != "staff:LA-cancel-cancellation-staff,customer:"+h.mailer.customer[0].MessageID {
		t.Fatalf("mail order = %v", h.mailer.order)
	}
	token := h.token(t)
	if job.TokenHash == nil || *job.TokenHash != hashConfirmationToken(token) || strings.Contains(job.Contracts, token) {
		t.Fatal("only the token's hash may be stored")
	}
	if !job.TokenExpiresAt.Equal(cancellationNow.Add(30*24*time.Hour)) || !job.StaffFallbackAt.Equal(cancellationNow.Add(72*time.Hour)) {
		t.Fatalf("expiry %v fallback %v", job.TokenExpiresAt, job.StaffFallbackAt)
	}
	if !job.NextAttemptAt.Equal(*job.StaffFallbackAt) || job.LockedUntil != nil || job.FinishedAt != nil {
		t.Fatalf("job must sleep until the staff fallback: %#v", job)
	}
	if h.source.finds[0] != testCustomer {
		t.Fatalf("looked up %q", h.source.finds[0])
	}
}

func TestStaffFallbackComesBeforeAnEarlyRenewal(t *testing.T) {
	contract := renewingContract("sub_1", "stripe")
	renewsAt := cancellationNow.Add(48 * time.Hour)
	contract.RenewsAt = &renewsAt
	h := newCancellationHarness(newCancellationAction(), newFakeSource(contract))

	h.awaitConfirmation(t)

	if job := h.store.snapshot(); !job.StaffFallbackAt.Equal(cancellationNow.Add(24 * time.Hour)) {
		t.Fatalf("fallback at %v, want 24 h before the renewal", job.StaffFallbackAt)
	}
	if len(h.mailer.staff) != 1 {
		t.Fatal("the fallback is not due yet")
	}
}

func TestStaffFallbackWaitsTwelveHoursAfterTheConfirmationMail(t *testing.T) {
	contract := renewingContract("sub_1", "stripe")
	renewsAt := cancellationNow.Add(12 * time.Hour)
	contract.RenewsAt = &renewsAt
	h := newCancellationHarness(newCancellationAction(), newFakeSource(contract))

	h.awaitConfirmation(t)

	job := h.store.snapshot()
	if len(h.mailer.staff) != 1 || !job.StaffFallbackAt.Equal(cancellationNow.Add(12*time.Hour)) || !job.NextAttemptAt.Equal(*job.StaffFallbackAt) {
		t.Fatalf("the fallback must not go out with the confirmation mail: mails=%v fallback=%v", h.mailer.order, job.StaffFallbackAt)
	}
	assertContainsAll(t, h.mailer.staff[0].Body, "by about 2026-12-14T00:00:00Z")
	h.runAt(cancellationNow.Add(12 * time.Hour))
	if len(h.mailer.staff) != 2 || h.mailer.staff[1].MessageID != "LA-cancel-cancellation-unconfirmed" {
		t.Fatalf("staff mails = %v", h.mailer.order)
	}
	if job := h.store.snapshot(); job.StaffFallbackSentAt == nil || !job.NextAttemptAt.Equal(*job.TokenExpiresAt) {
		t.Fatalf("after the fallback the job sleeps until the link expires: %#v", job)
	}
	assertContainsAll(t, h.mailer.staff[1].Body, "NOT verified", `"I did not submit this cancellation"`, "re-check the job status")
}

func TestUnconfirmedDeclarationGoesToStaffThenExpires(t *testing.T) {
	h := newCancellationHarness(newCancellationAction(), newFakeSource(renewingContract("sub_1", "stripe")))
	h.awaitConfirmation(t)

	h.runAt(cancellationNow.Add(71 * time.Hour))
	if len(h.mailer.staff) != 1 {
		t.Fatal("fallback sent early")
	}
	h.runAt(cancellationNow.Add(72 * time.Hour))
	if len(h.mailer.staff) != 2 || !strings.Contains(h.mailer.staff[1].Subject, "unconfirmed cancellation, process manually") {
		t.Fatalf("staff mails = %v", h.mailer.order)
	}
	h.runAt(cancellationNow.Add(30 * 24 * time.Hour))
	job := h.store.snapshot()
	if job.Status != jobExpired || job.FinishedAt == nil || len(h.mailer.staff) != 2 || len(h.mailer.customer) != 1 {
		t.Fatalf("job=%#v mails=%v", job, h.mailer.order)
	}
}

func TestConfirmedCancellationCancelsSelectedContracts(t *testing.T) {
	h := newCancellationHarness(newCancellationAction(), newFakeSource(renewingContract("sub_1", "stripe"), renewingContract("sub_2", "stripe")))
	h.awaitConfirmation(t)

	h.confirm(t, "c2")
	if h.wakes != 1 {
		t.Fatal("confirming must wake the worker")
	}
	h.runAt(cancellationNow.Add(time.Minute))

	if strings.Join(h.source.cancelCalls, ",") != "acct-9137/sub_2" {
		t.Fatalf("cancel calls = %v", h.source.cancelCalls)
	}
	result := h.result(t)
	if result.Outcome != jobDone || result.Contracts[1].State != contractCancelled || !result.Contracts[1].EndsAt.Equal(h.source.cancelEndsAt) {
		t.Fatalf("result = %#v", result)
	}
	if result.Contracts[0].State != contractRenewing || result.Contracts[0].Reason != reasonNotSelected {
		t.Fatalf("unselected contract changed: %#v", result.Contracts[0])
	}
	job := h.store.snapshot()
	if job.Status != jobDone || job.FinishedAt == nil || job.StaffResultSentAt == nil || job.ResultSentAt == nil {
		t.Fatalf("job = %#v", job)
	}
	assertContainsAll(t, h.mailer.customer[1].Body, "cancelled, the contract ends on 2 January 2027, 13:00 (Europe/Vienna) (12:00 UTC)",
		"not selected by you, the contract continues")
}

func TestConfirmedPayPalIsCancelledBecauseOwnershipIsProven(t *testing.T) {
	h := newCancellationHarness(newCancellationAction(), newFakeSource(renewingContract("sub_1", "paypal")))
	h.awaitConfirmation(t)
	h.confirm(t, "c1")
	h.runAt(cancellationNow.Add(time.Minute))

	if len(h.source.cancelCalls) != 1 || h.result(t).Contracts[0].State != contractCancelled {
		t.Fatalf("PayPal not cancelled after confirmation: %v %#v", h.source.cancelCalls, h.result(t))
	}
	if strings.Contains(h.mailer.customer[1].Body, "resume") {
		t.Fatal("a PayPal cancellation cannot be resumed")
	}
}

func TestGooglePlayIsNeverCancelledAndTheCustomerIsSentToPlay(t *testing.T) {
	h := newCancellationHarness(newCancellationAction(), newFakeSource(renewingContract("sub_1", "stripe"), renewingContract("gp_1", "googleplay")))
	h.awaitConfirmation(t)
	assertContainsAll(t, h.mailer.customer[0].Body, googlePlaySubscriptions)

	body, _ := json.Marshal(confirmationRequest{Token: h.token(t), ContractIDs: []string{"c2"}})
	if status, _ := callConfirmation(t, h.handler, "/confirm", string(body)); status != 400 {
		t.Fatal("a Google Play contract must not be selectable")
	}
	h.confirm(t, "c1")
	h.runAt(cancellationNow.Add(time.Minute))

	if strings.Join(h.source.cancelCalls, ",") != "acct-9137/sub_1" || h.result(t).Contracts[1].State != contractGooglePlay {
		t.Fatalf("calls=%v result=%#v", h.source.cancelCalls, h.result(t))
	}
	assertContainsAll(t, h.mailer.customer[1].Body, "Premium (SkyCofl, Google Play): purchased through Google Play; we will take care of it, and you can also cancel it yourself in Google Play: "+googlePlaySubscriptions)
	if h.store.snapshot().Status != jobManualReview {
		t.Fatal("a Google Play contract needs staff action")
	}
	assertContainsAll(t, h.mailer.staff[1].Body, "ACTION REQUIRED: cancel the subscriptions marked googleplay in the Google Play Console")
}

func TestOnlyEndingAndGooglePlayContractsAreReportedWithoutConfirmation(t *testing.T) {
	endsAt := cancellationNow.Add(48 * time.Hour)
	ending := renewingContract("sub_1", "stripe")
	ending.Status, ending.EndsAt = "cancelled", &endsAt
	h := newCancellationHarness(newCancellationAction(), newFakeSource(ending, renewingContract("gp_1", "googleplay")))

	h.runAt(cancellationNow)

	job := h.store.snapshot()
	if job.Status != jobManualReview || job.TokenHash != nil || job.FinishedAt == nil || len(h.source.cancelCalls) != 0 {
		t.Fatalf("Google Play needs staff, not a silent done: %#v", job)
	}
	if len(h.mailer.customer) != 1 || tokenInLink.MatchString(h.mailer.customer[0].Body) {
		t.Fatal("expected one status mail without a link")
	}
	assertContainsAll(t, h.mailer.customer[0].Body, "already cancelled, the contract ends on", "we will take care of it", googlePlaySubscriptions)
	assertContainsAll(t, h.mailer.staff[0].Body, "without a confirmation link", "ACTION REQUIRED: cancel the subscriptions marked googleplay in the Google Play Console")
}

func TestRejectGoesToStaffOnly(t *testing.T) {
	h := newCancellationHarness(newCancellationAction(), newFakeSource(renewingContract("sub_1", "stripe")))
	h.awaitConfirmation(t)

	body, _ := json.Marshal(confirmationRequest{Token: h.token(t)})
	if status, reply := callConfirmation(t, h.handler, "/reject", string(body)); status != 200 || reply != `{"status":"rejected"}` {
		t.Fatalf("reject answered %d %s", status, reply)
	}
	h.runAt(cancellationNow.Add(time.Minute))

	job := h.store.snapshot()
	if job.Status != jobRejected || job.FinishedAt == nil || len(h.source.cancelCalls) != 0 {
		t.Fatalf("job = %#v", job)
	}
	if len(h.mailer.customer) != 1 || len(h.mailer.staff) != 2 {
		t.Fatalf("mails = %v", h.mailer.order)
	}
	assertContainsAll(t, h.mailer.staff[1].Subject, "address owner says they did not submit this declaration")
	assertContainsAll(t, h.mailer.staff[1].Body, "The declaration stays on file")
}

func TestNotFoundSendsCautiousMail(t *testing.T) {
	expired := renewingContract("sub_1", "stripe")
	expired.Status = "expired"
	source := newFakeSource(expired)
	source.coverage = coverageOf([]accountResolver{&coflnetAccountResolver{}, bazaarProEmailResolver{}})
	h := newCancellationHarness(newCancellationAction(), source)

	h.runAt(cancellationNow)

	job := h.store.snapshot()
	if job.Status != jobNotFound || job.FinishedAt == nil || job.TokenHash != nil {
		t.Fatalf("job = %#v", job)
	}
	assertContainsAll(t, h.mailer.customer[0].Body, "we could not find an active subscription for this address in our systems", supportEmail)
	assertContainsAll(t, h.mailer.staff[0].Body, "Searched: Coflnet account via SkyIndexer; BazaarPro email account (login email as Payments user id",
		"Not searched automatically: legacy BazaarPro subscriptions billed by BazaarPro's own Stripe account; BazaarPro subscriptions booked on a linked Coflnet account whose email differs",
		"configure BAZAARPRO_INTERNAL_URL", "Check BazaarPro if the declarant mentions BazaarPro")
}

func TestNotFoundStaffMailWithTheBazaarProEndpointHasNoLinkedAccountGap(t *testing.T) {
	source := newFakeSource()
	source.coverage = coverageOf([]accountResolver{&coflnetAccountResolver{}, &bazaarProAccountResolver{}})
	h := newCancellationHarness(newCancellationAction(), source)

	h.runAt(cancellationNow)

	assertContainsAll(t, h.mailer.staff[0].Body, "via the BazaarPro internal API (login email account, and BazaarPro plans on the linked Coflnet account)",
		"login email as Payments user id, for deleted BazaarPro users",
		"Not searched automatically: legacy BazaarPro subscriptions billed by BazaarPro's own Stripe account.")
	assertContainsNone(t, h.mailer.staff[0].Body, "linked Coflnet account whose email differs")
}

func TestLookupErrorsRetryThenGoToStaff(t *testing.T) {
	source := newFakeSource()
	source.findErr = &upstreamStatusError{service: "indexer", status: 502}
	h := newCancellationHarness(newCancellationAction(), source)

	at := cancellationNow
	for attempt := 1; attempt < cancellationMaxAttempts; attempt++ {
		h.runAt(at)
		at = h.store.snapshot().NextAttemptAt
	}
	if len(h.mailer.order) != 0 || h.store.snapshot().Status != jobPending {
		t.Fatal("transient errors must be retried silently")
	}
	h.runAt(at)

	job := h.store.snapshot()
	if job.Status != jobLookupFailed || job.FinishedAt == nil || len(h.mailer.customer) != 0 || len(h.mailer.staff) != 1 {
		t.Fatalf("job=%#v mails=%v", job, h.mailer.order)
	}
	assertContainsAll(t, h.mailer.staff[0].Body, "ACTION REQUIRED", "indexer answered HTTP 502")
}

func TestBusySubscriptionIsRetriedAndProgressKept(t *testing.T) {
	source := newFakeSource(renewingContract("sub_1", "stripe"), renewingContract("sub_2", "stripe"))
	h := newCancellationHarness(newCancellationAction(), source)
	h.awaitConfirmation(t)
	h.confirm(t, "c1", "c2")
	source.cancelErrs["sub_2"] = errors.Join(errSubscriptionBusy, &upstreamStatusError{service: "payments", status: 400})

	h.runAt(cancellationNow.Add(time.Minute))

	job := h.store.snapshot()
	progress := h.result(t)
	if job.Status != jobProcessing || job.CompletedAt != nil || !progress.Contracts[0].Processed || progress.Contracts[1].Processed {
		t.Fatalf("job=%s progress=%#v", job.Status, progress)
	}
	delete(source.cancelErrs, "sub_2")
	h.runAt(job.NextAttemptAt)

	if strings.Join(source.cancelCalls, ",") != "acct-9137/sub_1,acct-9137/sub_2,acct-9137/sub_2" {
		t.Fatalf("a cancelled contract was cancelled again: %v", source.cancelCalls)
	}
	if result := h.result(t); result.Outcome != jobDone || result.Contracts[1].State != contractCancelled {
		t.Fatalf("result = %#v", result)
	}
}

func TestRefusedCancellationFailsOnlyThatContract(t *testing.T) {
	source := newFakeSource(renewingContract("sub_1", "stripe"), renewingContract("sub_2", "stripe"))
	source.cancelErrs["sub_1"] = errors.Join(errCancelRejected, &upstreamStatusError{service: "payments", status: 400})
	h := newCancellationHarness(newCancellationAction(), source)
	h.awaitConfirmation(t)
	h.confirm(t, "c1", "c2")

	h.runAt(cancellationNow.Add(time.Minute))

	result := h.result(t)
	if result.Outcome != jobFailed || result.Contracts[0].State != contractFailed || result.Contracts[0].Reason != reasonCancelRejected ||
		result.Contracts[1].State != contractCancelled {
		t.Fatalf("result = %#v", result)
	}
	assertContainsAll(t, h.mailer.staff[1].Body, "ACTION REQUIRED", "Payments refused the cancellation (HTTP 400)")
	assertContainsAll(t, h.mailer.customer[1].Body, "our staff will process its cancellation")
}

func TestUnconfirmedCancelIsReportedAsCancelledOnRetry(t *testing.T) {
	source := newFakeSource(renewingContract("sub_1", "stripe"))
	source.staleAfterCancel = true
	h := newCancellationHarness(newCancellationAction(), source)
	h.awaitConfirmation(t)
	h.confirm(t, "c1")

	h.runAt(cancellationNow.Add(time.Minute))
	if h.store.snapshot().Status != jobProcessing || h.result(t).Contracts[0].Reason != reasonCancelRequested {
		t.Fatalf("an unconfirmed cancel must be retried: %#v", h.result(t))
	}
	endsAt := cancellationNow.Add(10 * 24 * time.Hour)
	source.contracts[0].Status, source.contracts[0].EndsAt = "cancelled", &endsAt
	h.runAt(h.store.snapshot().NextAttemptAt)

	if len(source.cancelCalls) != 1 || h.result(t).Contracts[0].State != contractCancelled {
		t.Fatalf("calls=%v result=%#v", source.cancelCalls, h.result(t))
	}
}

func TestExecutionRetriesExhaustedKeepsWhatIsDone(t *testing.T) {
	source := newFakeSource(renewingContract("sub_1", "stripe"), renewingContract("sub_2", "stripe"))
	source.cancelErrs["sub_2"] = &upstreamStatusError{service: "payments", status: 503}
	h := newCancellationHarness(newCancellationAction(), source)
	h.awaitConfirmation(t)
	h.confirm(t, "c1", "c2")

	at := cancellationNow.Add(time.Minute)
	for attempt := 1; attempt <= cancellationMaxAttempts; attempt++ {
		h.runAt(at)
		at = h.store.snapshot().NextAttemptAt
	}

	result := h.result(t)
	if result.Outcome != jobFailed || result.Contracts[0].State != contractCancelled ||
		result.Contracts[1].State != contractFailed || result.Contracts[1].Reason != reasonRetriesExhausted {
		t.Fatalf("result = %#v", result)
	}
	assertContainsAll(t, h.mailer.staff[1].Body, "Last error: payments answered HTTP 503")
}

func TestRequestedEndDate(t *testing.T) {
	tests := []struct {
		requestedEnd string
		state        string
	}{
		{"2027-01-02", contractCancelled}, // the period end date (Vienna) itself
		{"2026-12-20", contractCancelled}, // before the period end: period end is the earliest date
		{"2027-01-03", contractManualReview},
	}
	for _, test := range tests {
		t.Run(test.requestedEnd, func(t *testing.T) {
			action := newCancellationAction()
			action.RequestedEnd = test.requestedEnd
			h := newCancellationHarness(action, newFakeSource(renewingContract("sub_1", "stripe")))
			h.awaitConfirmation(t)
			h.confirm(t, "c1")
			h.runAt(cancellationNow.Add(time.Minute))
			if state := h.result(t).Contracts[0].State; state != test.state {
				t.Fatalf("state = %s, want %s", state, test.state)
			}
		})
	}
}

func TestSuspendedContractGoesToStaffAfterConfirmation(t *testing.T) {
	pastDue := renewingContract("sub_1", "stripe")
	pastDue.Status = "past_due"
	h := newCancellationHarness(newCancellationAction(), newFakeSource(pastDue))
	h.awaitConfirmation(t)
	h.confirm(t, "c1")
	h.runAt(cancellationNow.Add(time.Minute))

	result := h.result(t)
	if len(h.source.cancelCalls) != 0 || result.Outcome != jobManualReview || result.Contracts[0].Reason != reasonSuspended {
		t.Fatalf("calls=%v result=%#v", h.source.cancelCalls, result)
	}
}

func TestExtraordinaryCancellationCancelsAtPeriodEndAndFlagsReview(t *testing.T) {
	action := newCancellationAction()
	action.TerminationType = "extraordinary"
	h := newCancellationHarness(action, newFakeSource(renewingContract("sub_1", "stripe")))
	h.awaitConfirmation(t)
	h.confirm(t, "c1")
	h.runAt(cancellationNow.Add(time.Minute))

	if h.result(t).Contracts[0].State != contractCancelled {
		t.Fatal("extraordinary terminations are cancelled at period end")
	}
	assertContainsAll(t, h.mailer.customer[1].Body, "Our staff will review your request for extraordinary (immediate) termination")
	assertContainsAll(t, h.mailer.staff[1].Body, "ACTION REQUIRED: the customer declared an extraordinary termination")
}

func TestUnprovenCancellationWaitsForReceipt(t *testing.T) {
	for name, source := range map[string]*fakeSource{
		"contract found": newFakeSource(renewingContract("sub_1", "stripe")),
		"none found":     newFakeSource(),
	} {
		t.Run(name, func(t *testing.T) {
			h := newCancellationHarness(newCancellationAction(), source)
			h.store.receiptErr = errors.New("database down")
			h.runAt(cancellationNow)
			h.store.receiptErr, h.store.receiptSent = nil, false
			h.runAt(h.store.snapshot().NextAttemptAt)

			job := h.store.snapshot()
			if job.Status != jobPending || job.LockedUntil != nil || len(h.mailer.order) != 0 {
				t.Fatalf("job=%#v mails=%v", job, h.mailer.order)
			}
			h.store.receiptSent = true
			h.runAt(job.NextAttemptAt)
			if len(h.mailer.customer) != 1 {
				t.Fatalf("mails = %v", h.mailer.order)
			}
		})
	}
}

func TestLookupErrorsWhileTheReceiptIsUnsentNeverGoToStaff(t *testing.T) {
	source := newFakeSource()
	source.findErr = &upstreamStatusError{service: "indexer", status: 502}
	h := newCancellationHarness(newCancellationAction(), source)
	h.store.receiptSent = false
	h.store.job.AttemptCount = cancellationMaxAttempts

	h.runAt(cancellationNow)

	if job := h.store.snapshot(); job.Status != jobPending || !job.NextAttemptAt.After(cancellationNow) || len(h.mailer.order) != 0 {
		t.Fatalf("job=%#v mails=%v", job, h.mailer.order)
	}
}

func TestConfirmationMailFailureRetriesWithANewTokenWithoutResendingStaff(t *testing.T) {
	h := newCancellationHarness(newCancellationAction(), newFakeSource(renewingContract("sub_1", "stripe")))
	h.mailer.customerErr = errors.New("smtp down")

	h.runAt(cancellationNow)
	firstHash := *h.store.snapshot().TokenHash
	h.mailer.customerErr = nil
	h.runAt(h.store.snapshot().NextAttemptAt)

	job := h.store.snapshot()
	if len(h.mailer.staff) != 1 || len(h.mailer.customer) != 1 || job.CustomerNoticeSentAt == nil {
		t.Fatalf("mails = %v", h.mailer.order)
	}
	if *job.TokenHash == firstHash || *job.TokenHash != hashConfirmationToken(h.token(t)) {
		t.Fatal("the mailed token must be the stored one, replaced on retry")
	}
}

func TestResultMailFailureRetriesWithoutResendingStaff(t *testing.T) {
	h := newCancellationHarness(newCancellationAction(), newFakeSource(renewingContract("sub_1", "stripe")))
	h.awaitConfirmation(t)
	h.confirm(t, "c1")
	h.mailer.customerErr = errors.New("smtp down")
	h.runAt(cancellationNow.Add(time.Minute))
	h.mailer.customerErr = nil
	h.runAt(h.store.snapshot().NextAttemptAt)

	if len(h.mailer.staff) != 2 || len(h.mailer.customer) != 2 || len(h.source.cancelCalls) != 1 || h.store.snapshot().FinishedAt == nil {
		t.Fatalf("mails=%v calls=%v", h.mailer.order, h.source.cancelCalls)
	}
}

func TestScheduleDoesNotPostponeAConfirmationThatArrivedMeanwhile(t *testing.T) {
	h := newCancellationHarness(newCancellationAction(), newFakeSource(renewingContract("sub_1", "stripe")))
	h.awaitConfirmation(t)
	job := h.store.snapshot()
	h.confirm(t, "c1")

	// A worker that still saw awaiting_confirmation schedules the fallback.
	h.worker.schedule(job, *job.StaffFallbackAt)

	if !h.store.snapshot().NextAttemptAt.Equal(cancellationNow) {
		t.Fatal("the confirmed job must stay due")
	}
}

func TestClassifySubscription(t *testing.T) {
	future := cancellationNow.Add(time.Hour)
	past := cancellationNow.Add(-time.Hour)
	tests := []struct {
		status string
		endsAt *time.Time
		want   subscriptionState
	}{
		{"active", nil, stateRenewing},
		{"on_trial", nil, stateRenewing},
		{"active", &future, stateSuspended},
		{"cancelled", &future, stateEnding},
		{"cancelled", nil, stateSuspended},
		{"cancelled", &past, stateInactive},
		{"expired", nil, stateInactive},
		{"pending", nil, stateInactive},
		{"past_due", nil, stateSuspended},
		{"paused", nil, stateSuspended},
		{"something_new", nil, stateSuspended},
	}
	for _, test := range tests {
		if got := classifySubscription(Contract{Status: test.status, EndsAt: test.endsAt}, cancellationNow); got != test.want {
			t.Errorf("%s endsAt=%v: got %v want %v", test.status, test.endsAt, got, test.want)
		}
	}
}

type fakeCancellationPending struct{ oldest *time.Time }

func (f *fakeCancellationPending) OldestPendingLegalCancellation(time.Time) (*time.Time, error) {
	return f.oldest, nil
}

func TestCancellationPendingGauge(t *testing.T) {
	oldest := cancellationNow.Add(-90 * time.Second)
	UpdateCancellationPendingGauge(&fakeCancellationPending{oldest: &oldest}, cancellationNow)
	if got := gaugeValue(legalCancellationOldestPending); got != 90 {
		t.Fatalf("gauge = %v", got)
	}
	UpdateCancellationPendingGauge(&fakeCancellationPending{}, cancellationNow)
	if got := gaugeValue(legalCancellationOldestPending); got != 0 {
		t.Fatalf("gauge = %v", got)
	}
}

func TestUnselectedContractsAreReportedAsNotSelected(t *testing.T) {
	pastDue := renewingContract("sub_2", "stripe")
	pastDue.Status = "past_due"
	h := newCancellationHarness(newCancellationAction(), newFakeSource(renewingContract("sub_1", "stripe"), pastDue))
	h.awaitConfirmation(t)
	h.confirm(t, "c1")
	token := h.token(t)

	_, before := callConfirmation(t, h.handler, "/view", tokenBody(token))
	assertContainsAll(t, before, `"id":"c2","service":"SkyCofl","product":"Premium","provider":"stripe","state":"manual_review","renewsAt":"2027-01-02T12:00:00Z","endsAt":null,"selectable":false,"notSelected":true`)
	h.runAt(cancellationNow.Add(time.Minute))

	if job := h.store.snapshot(); job.Status != jobDone {
		t.Fatalf("an unselected contract must not need staff: %s", job.Status)
	}
	assertContainsAll(t, h.mailer.customer[1].Body, "- Premium (SkyCofl, Stripe): not selected by you, the contract continues")
	assertContainsNone(t, h.mailer.customer[1].Body, "our staff will process")
	assertContainsNone(t, h.mailer.staff[1].Body, "ACTION REQUIRED")
	_, after := callConfirmation(t, h.handler, "/view", tokenBody(token))
	assertContainsAll(t, after, `"state":"cancelled"`, `"notSelected":true`)
}

func TestNoStaffFallbackAfterADecisionArrivedMeanwhile(t *testing.T) {
	h := newCancellationHarness(newCancellationAction(), newFakeSource(renewingContract("sub_1", "stripe")))
	h.awaitConfirmation(t)
	hash := *h.store.snapshot().TokenHash
	fallbackAt := cancellationNow.Add(72 * time.Hour)
	h.store.onLoad = func() {
		h.store.onLoad = nil
		if decided, _ := h.store.DecideLegalCancellation(hash, jobConfirmed, `["c1"]`, fallbackAt); !decided {
			t.Error("decision not stored")
		}
	}

	h.runAt(fallbackAt)

	if len(h.mailer.staff) != 1 {
		t.Fatalf("a fallback went out after the confirmation: %v", h.mailer.order)
	}
	if job := h.store.snapshot(); !job.NextAttemptAt.Equal(fallbackAt) || job.LockedUntil != nil {
		t.Fatalf("the confirmed job must stay due and be released: %#v", job)
	}
	h.runAt(fallbackAt)
	if h.store.snapshot().Status != jobDone || len(h.source.cancelCalls) != 1 {
		t.Fatalf("confirmation not processed: %s", h.store.snapshot().Status)
	}
}

func TestStaleDeclarationIsLeftToStaff(t *testing.T) {
	action := newCancellationAction()
	action.ReceivedAt = cancellationNow.Add(-8 * 24 * time.Hour)
	h := newCancellationHarness(action, newFakeSource(renewingContract("sub_1", "stripe")))

	h.runAt(cancellationNow)

	job := h.store.snapshot()
	if job.Status != jobStale || job.FinishedAt == nil || len(h.source.finds) != 0 || len(h.mailer.order) != 0 {
		t.Fatalf("job=%#v finds=%v mails=%v", job, h.source.finds, h.mailer.order)
	}

	action.ReceivedAt = cancellationNow.Add(-6 * 24 * time.Hour)
	recent := newCancellationHarness(action, newFakeSource(renewingContract("sub_1", "stripe")))
	recent.awaitConfirmation(t)
}

func TestLostCancelResponseIsReportedAsCancelledOnRetry(t *testing.T) {
	source := newFakeSource(renewingContract("sub_1", "stripe"))
	source.cancelErrs["sub_1"] = context.DeadlineExceeded
	source.cancelThenFail = true
	h := newCancellationHarness(newCancellationAction(), source)
	h.awaitConfirmation(t)
	h.confirm(t, "c1")

	h.runAt(cancellationNow.Add(time.Minute))
	if h.store.snapshot().Status != jobProcessing || h.result(t).Contracts[0].Reason != reasonCancelRequested {
		t.Fatalf("the marker must survive a lost response: %#v", h.result(t))
	}
	h.runAt(h.store.snapshot().NextAttemptAt)

	if len(source.cancelCalls) != 1 || h.result(t).Contracts[0].State != contractCancelled {
		t.Fatalf("calls=%v result=%#v", source.cancelCalls, h.result(t))
	}
	assertContainsAll(t, h.mailer.customer[1].Body, "cancelled, the contract ends on", "you can resume the subscription")
}

func TestContractThatEndedBeforeProcessingIsReportedAsEnded(t *testing.T) {
	source := newFakeSource(renewingContract("sub_1", "stripe"))
	h := newCancellationHarness(newCancellationAction(), source)
	h.awaitConfirmation(t)
	h.confirm(t, "c1")
	endedAt := cancellationNow.Add(-time.Hour)
	source.contracts[0].Status, source.contracts[0].EndsAt = "expired", &endedAt

	h.runAt(cancellationNow.Add(time.Minute))

	if len(source.cancelCalls) != 0 || h.result(t).Contracts[0].Reason != reasonEnded {
		t.Fatalf("calls=%v result=%#v", source.cancelCalls, h.result(t))
	}
	assertContainsAll(t, h.mailer.customer[1].Body, "- Premium (SkyCofl, Stripe): the contract has already ended")
	assertContainsNone(t, h.mailer.customer[1].Body, "already cancelled")
}

func TestContractResumedAfterLookupIsNotCancelledWithoutSelection(t *testing.T) {
	endsAt := cancellationNow.Add(48 * time.Hour)
	ending := renewingContract("sub_1", "stripe")
	ending.Status, ending.EndsAt = "cancelled", &endsAt
	source := newFakeSource(ending, renewingContract("sub_2", "stripe"))
	h := newCancellationHarness(newCancellationAction(), source)
	h.awaitConfirmation(t)
	h.confirm(t, "c2")
	source.contracts[0].Status, source.contracts[0].EndsAt = "active", nil

	h.runAt(cancellationNow.Add(time.Minute))

	if strings.Join(source.cancelCalls, ",") != "acct-9137/sub_2" {
		t.Fatalf("only the selected contract may be cancelled: %v", source.cancelCalls)
	}
	resumed := h.result(t).Contracts[0]
	if resumed.State != contractManualReview || resumed.Reason != reasonResumed {
		t.Fatalf("resumed contract = %#v", resumed)
	}
	if h.store.snapshot().Status != jobManualReview {
		t.Fatal("a resumed contract needs staff")
	}
}
