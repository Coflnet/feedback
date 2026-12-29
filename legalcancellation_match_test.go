package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

const testPaymentID = "12A34567BC890123D"

func namingAction(contractText string) *LegalAction {
	action := newCancellationAction()
	action.ContractIdentifier = contractText
	return action
}

func newWithdrawalAction(contractText string) *LegalAction {
	action := namingAction(contractText)
	action.Action = "withdrawal"
	action.TerminationType, action.RequestedEnd = "", ""
	return action
}

func sourceWithPayment(contracts ...Contract) *fakeSource {
	source := newFakeSource(contracts...)
	source.paymentIDs = map[string][]string{contracts[0].ExternalID: {"in_other1234567", testPaymentID}}
	return source
}

func TestPaymentIDCandidates(t *testing.T) {
	tests := map[string][]string{
		testPaymentID:                          {testPaymentID},
		"PayPal: 12a34567bc890123d, thanks":    {"12a34567bc890123d"},
		"sub_1ABCDEFGHIJK/in_9ABCDEFGHIJK.":    {"sub_1ABCDEFGHIJK", "in_9ABCDEFGHIJK"},
		"1234567890123456":                     nil, // numeric ids are guessable
		"premiumsubscription":                  nil,
		"I-ABC123":                             nil,
		"12A34567BC0":                          nil, // 11 characters
		"12A34567BC03":                         {"12A34567BC03"},
		"\u0665\u0665abcdefghijkl":             nil, // only ASCII digits count
		"Version: premium-service-2026-07-28":  {"premium-service-2026-07-28"},
		"my subscription":                      nil,
		"":                                     nil,
		"12A34567 BC890123D (split by spaces)": nil,
	}
	for text, want := range tests {
		if got := paymentIDCandidates(text); !slices.Equal(got, want) {
			t.Errorf("paymentIDCandidates(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestNamedPaymentCancelsWithoutTheLink(t *testing.T) {
	tests := map[string]string{
		"payment id":                 testPaymentID,
		"payment id, other spelling": "Zahlung " + strings.ToLower(testPaymentID),
		"subscription id":            "sub_1ABCDEFGHIJK",
	}
	for name, text := range tests {
		t.Run(name, func(t *testing.T) {
			h := newCancellationHarness(namingAction(text), sourceWithPayment(renewingContract("sub_1ABCDEFGHIJK", "paypal")))

			h.runAt(cancellationNow)

			job := h.store.snapshot()
			if job.Status != jobDone || job.FinishedAt == nil || job.DecidedAt != nil || job.TokenHash != nil || job.Selected != `["c1"]` {
				t.Fatalf("job = %#v", job)
			}
			if len(h.source.cancelCalls) != 1 || len(h.mailer.customer) != 1 || len(h.mailer.staff) != 1 {
				t.Fatalf("cancels=%v mails=%v", h.source.cancelCalls, h.mailer.order)
			}
			assertContainsAll(t, h.mailer.customer[0].Body, "cancelled, the contract ends on")
			assertContainsNone(t, h.mailer.customer[0].Body, "confirm#t=")
			assertContainsAll(t, h.mailer.staff[0].Body, "without the confirmation link because the declaration named")
			assertContainsAll(t, h.mailer.staff[0].Body, "the customer is being sent the result")
			assertContainsNone(t, h.mailer.staff[0].Body, "address owner confirmed")
		})
	}
}

func TestDeclarationsWithoutAProvenContractKeepTheLink(t *testing.T) {
	renewing, second := renewingContract("sub_1ABCDEFGHIJK", "stripe"), renewingContract("sub_2ABCDEFGHIJK", "stripe")
	suspended := renewingContract("sub_1ABCDEFGHIJK", "stripe")
	suspended.Status = "past_due"
	numeric := renewingContract("1234567890123", "lemonsqueezy")
	tests := []struct {
		name, text string
		contracts  []Contract
		checks     int
	}{
		{"no id", "my subscription", []Contract{renewing}, 0},
		{"numeric id", "1234567890123", []Contract{numeric}, 0},
		{"unknown id", "99X34567BC890123D", []Contract{renewing}, 1},
		{"part of an id", testPaymentID[:14], []Contract{renewing}, 1},
		{"two selectable contracts", testPaymentID, []Contract{renewing, second}, 0},
		{"suspended contract", testPaymentID, []Contract{suspended}, 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := sourceWithPayment(test.contracts...)
			h := newCancellationHarness(namingAction(test.text), source)

			h.awaitConfirmation(t)

			if h.token(t) == "" || len(source.cancelCalls) != 0 || source.paymentIDCalls != test.checks {
				t.Fatalf("cancels=%v checks=%d, want %d", source.cancelCalls, source.paymentIDCalls, test.checks)
			}
		})
	}
}

func TestNamedContractLeavesAGooglePlayContractAlone(t *testing.T) {
	source := sourceWithPayment(renewingContract("sub_1", "stripe"), renewingContract("play_1", "googleplay"))
	h := newCancellationHarness(namingAction(testPaymentID), source)

	h.runAt(cancellationNow)

	if job := h.store.snapshot(); job.Status != jobDone || len(source.cancelCalls) != 1 {
		t.Fatalf("status=%s cancels=%v", job.Status, source.cancelCalls)
	}
	assertContainsNone(t, h.mailer.staff[0].Body, "Google Play Console", "Play Console")
	assertContainsAll(t, h.mailer.customer[0].Body, "the contract continues")
}

func TestDirectCancellationKeepsALaterRequestedEndForStaff(t *testing.T) {
	action := namingAction(testPaymentID)
	action.RequestedEnd = "2027-06-01"
	h := newCancellationHarness(action, sourceWithPayment(renewingContract("sub_1", "stripe")))

	h.runAt(cancellationNow)

	if job := h.store.snapshot(); job.Status != jobManualReview || len(h.source.cancelCalls) != 0 {
		t.Fatalf("status=%s cancels=%v", job.Status, h.source.cancelCalls)
	}
}

func TestLookupAttemptsDoNotUseUpTheExecutionRetries(t *testing.T) {
	h := newCancellationHarness(namingAction(testPaymentID), sourceWithPayment(renewingContract("sub_1", "stripe")))
	h.store.job.AttemptCount = cancellationMaxAttempts - 1
	h.source.cancelErrs["sub_1"] = errSubscriptionBusy

	h.runAt(cancellationNow)

	job := h.store.snapshot()
	if job.Status != jobProcessing || job.AttemptCount != 1 || len(h.mailer.order) != 0 {
		t.Fatalf("status=%s attempts=%d mails=%v", job.Status, job.AttemptCount, h.mailer.order)
	}
	delete(h.source.cancelErrs, "sub_1")
	h.runAt(job.NextAttemptAt)
	if job = h.store.snapshot(); job.Status != jobDone {
		t.Fatalf("status = %s", job.Status)
	}
}

// waitingHarness holds a job whose payment id check failed at lookup, like
// one that was already waiting when the check was introduced.
func waitingHarness(t *testing.T) *cancellationHarness {
	t.Helper()
	source := sourceWithPayment(renewingContract("sub_1", "paypal"))
	source.paymentIDsErr = errors.New("unreachable")
	h := newCancellationHarness(namingAction(testPaymentID), source)
	h.store.job.AttemptCount = paymentCheckAttempts - 1
	h.awaitConfirmation(t)
	source.paymentIDsErr = nil
	return h
}

func TestWaitingJobIsRecheckedAfterAStart(t *testing.T) {
	h := waitingHarness(t)

	h.worker.queueExisting(cancellationNow.Add(time.Hour))
	due := h.store.snapshot().NextAttemptAt
	if !due.Equal(cancellationNow.Add(time.Hour)) {
		t.Fatalf("due at %v", due)
	}
	h.runAt(due)

	job := h.store.snapshot()
	if job.Status != jobDone || len(h.source.cancelCalls) != 1 || job.StaffFallbackSentAt != nil {
		t.Fatalf("status=%s cancels=%v mails=%v", job.Status, h.source.cancelCalls, h.mailer.order)
	}
	if !job.StaffFallbackAt.Equal(due) {
		t.Fatalf("the pending gauge must count from the recheck, got %v", job.StaffFallbackAt)
	}
	if len(h.mailer.customer) != 2 || len(h.mailer.staff) != 2 {
		t.Fatalf("mails = %v", h.mailer.order)
	}
}

// Once the fallback mail may have gone out staff handle the contract, even if
// recording the mail failed.
func TestJobHandedToStaffIsNeverCancelledByTheRecheck(t *testing.T) {
	h := waitingHarness(t)

	h.runAt(*h.store.snapshot().StaffFallbackAt)
	if len(h.mailer.staff) != 2 || len(h.source.cancelCalls) != 0 {
		t.Fatalf("mails=%v cancels=%v", h.mailer.order, h.source.cancelCalls)
	}
	h.store.job.StaffFallbackSentAt = nil
	h.runAt(h.store.snapshot().StaffFallbackAt.Add(time.Hour))
	h.runAt(*h.store.snapshot().TokenExpiresAt)

	if job := h.store.snapshot(); job.Status != jobExpired || len(h.source.cancelCalls) != 0 {
		t.Fatalf("status=%s cancels=%v", job.Status, h.source.cancelCalls)
	}
}

func TestRecheckWithoutAMatchSleepsAgainWithoutMails(t *testing.T) {
	for name, text := range map[string]string{"no id": "my subscription", "unknown id": "99X34567BC890123D"} {
		t.Run(name, func(t *testing.T) {
			h := newCancellationHarness(namingAction(text), sourceWithPayment(renewingContract("sub_1", "stripe")))
			h.awaitConfirmation(t)
			before := h.store.snapshot()

			h.worker.queueExisting(cancellationNow.Add(time.Hour))
			h.runAt(h.store.snapshot().NextAttemptAt)

			after := h.store.snapshot()
			if after.Status != jobAwaitingConfirmation || !after.NextAttemptAt.Equal(*before.StaffFallbackAt) || *after.TokenHash != *before.TokenHash {
				t.Fatalf("job = %#v", after)
			}
			if len(h.mailer.order) != 2 {
				t.Fatalf("no mail may be sent twice: %v", h.mailer.order)
			}
			h.runAt(after.NextAttemptAt)
			h.worker.rechecked = false
			h.worker.queueExisting(after.NextAttemptAt.Add(time.Minute))
			after = h.store.snapshot()
			if len(h.mailer.staff) != 2 || !after.NextAttemptAt.Equal(*after.TokenExpiresAt) {
				t.Fatalf("the fallback goes out once, then the job sleeps until expiry: mails=%v next=%v", h.mailer.order, after.NextAttemptAt)
			}
		})
	}
}

func TestOwnerDecisionDuringTheRecheckWins(t *testing.T) {
	for _, status := range []string{jobRejected, jobConfirmed} {
		t.Run(status, func(t *testing.T) {
			h := waitingHarness(t)
			at := cancellationNow.Add(time.Hour)
			h.worker.queueExisting(at)
			h.source.onPaymentIDs = func() {
				selected := ""
				if status == jobConfirmed {
					selected = `["c1"]`
				}
				if decided, _ := h.store.DecideLegalCancellation(*h.store.snapshot().TokenHash, status, selected, at); !decided {
					t.Error("decision not stored")
				}
			}

			h.runAt(at)

			job := h.store.snapshot()
			if job.DecidedAt == nil || job.FinishedAt == nil {
				t.Fatalf("job = %#v", job)
			}
			if status == jobRejected && (job.Status != jobRejected || len(h.source.cancelCalls) != 0) {
				t.Fatalf("a rejected job was cancelled: %s %v", job.Status, h.source.cancelCalls)
			}
			if status == jobConfirmed && (job.Status != jobDone || len(h.source.cancelCalls) != 1) {
				t.Fatalf("status=%s cancels=%v", job.Status, h.source.cancelCalls)
			}
		})
	}
}

func TestRejectedJobIsNeverRechecked(t *testing.T) {
	h := waitingHarness(t)
	hash := *h.store.snapshot().TokenHash
	if decided, _ := h.store.DecideLegalCancellation(hash, jobRejected, "", cancellationNow); !decided {
		t.Fatal("decision not stored")
	}
	checks := h.source.paymentIDCalls

	h.worker.queueExisting(cancellationNow)
	h.runAt(cancellationNow.Add(time.Hour))

	if h.source.paymentIDCalls != checks || len(h.source.cancelCalls) != 0 || h.store.snapshot().Status != jobRejected {
		t.Fatalf("cancels=%v status=%s", h.source.cancelCalls, h.store.snapshot().Status)
	}
}

func TestWithdrawalNamingItsPaymentStopsTheRenewal(t *testing.T) {
	h := newCancellationHarness(newWithdrawalAction(testPaymentID), sourceWithPayment(renewingContract("sub_1", "stripe")))

	h.runAt(cancellationNow)

	if job := h.store.snapshot(); job.Status != withdrawalPrefix+jobDone || job.FinishedAt == nil || len(h.source.cancelCalls) != 1 {
		t.Fatalf("status=%s cancels=%v", job.Status, h.source.cancelCalls)
	}
	if want := []string{"staff:LA-cancel-withdrawal-staff", "customer:LA-cancel-withdrawal-result"}; !slices.Equal(h.mailer.order, want) {
		t.Fatalf("mails = %v", h.mailer.order)
	}
	assertContainsAll(t, h.mailer.staff[0].Body, "Renewal: STOPPED", "The customer is being told so")
}

func TestWithdrawalWithoutAMatchOnlyGoesToStaff(t *testing.T) {
	renewing := renewingContract("sub_1", "stripe")
	ending := renewingContract("sub_2", "stripe")
	ending.Status, ending.EndsAt = "cancelled", ending.RenewsAt
	scoped := newWithdrawalAction(testPaymentID)
	scoped.Scope = "only the last month"
	tests := []struct {
		name   string
		action *LegalAction
		source *fakeSource
		want   string
	}{
		{"no contract", newWithdrawalAction(testPaymentID), newFakeSource(), "Contracts found: none"},
		{"no id", newWithdrawalAction("Version: premium-service-start-2026-07-28"), sourceWithPayment(renewing), "subscription sub_1"},
		{"two contracts", newWithdrawalAction(testPaymentID), sourceWithPayment(renewing, renewingContract("sub_3", "paypal")), "subscription sub_3"},
		{"already ending", newWithdrawalAction(testPaymentID), sourceWithPayment(ending), "subscription sub_2"},
		{"limited scope", scoped, sourceWithPayment(renewing), "only the last month"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newCancellationHarness(test.action, test.source)

			h.runAt(cancellationNow)
			h.runAt(cancellationNow.Add(80 * time.Hour))

			job := h.store.snapshot()
			if job.Status != withdrawalPrefix+jobManualReview || job.FinishedAt == nil || job.TokenHash != nil || len(test.source.cancelCalls) != 0 {
				t.Fatalf("job=%#v cancels=%v", job, test.source.cancelCalls)
			}
			assertOneWithdrawalStaffMail(t, h)
			assertContainsAll(t, h.mailer.staff[0].Body, test.want, "Renewal: NOT confirmed as stopped")
		})
	}
}

func assertOneWithdrawalStaffMail(t *testing.T, h *cancellationHarness) {
	t.Helper()
	if len(h.mailer.staff) != 1 || len(h.mailer.customer) != 0 {
		t.Fatalf("want exactly one staff mail and no customer mail: %v", h.mailer.order)
	}
	assertContainsAll(t, h.mailer.staff[0].Subject, "ACTION REQUIRED: withdrawal, refund deadline ")
}

func TestWithdrawalLookupFailureGoesToStaffOnce(t *testing.T) {
	source := newFakeSource()
	source.findErr = &upstreamStatusError{service: "payments", status: 503}
	h := newCancellationHarness(newWithdrawalAction(testPaymentID), source)
	at := cancellationNow
	for range cancellationMaxAttempts {
		h.runAt(at)
		at = h.store.snapshot().NextAttemptAt
	}

	if job := h.store.snapshot(); job.Status != withdrawalPrefix+jobLookupFailed || job.FinishedAt == nil {
		t.Fatalf("job = %#v", job)
	}
	assertOneWithdrawalStaffMail(t, h)
	assertContainsAll(t, h.mailer.staff[0].Body, "Last error: ", "Contracts found: not looked up")
}

func TestWithdrawalWhoseRenewalCannotBeStoppedGoesToStaffOnly(t *testing.T) {
	source := sourceWithPayment(renewingContract("sub_1", "stripe"))
	source.cancelErrs["sub_1"] = errCancelRejected
	h := newCancellationHarness(newWithdrawalAction(testPaymentID), source)

	h.runAt(cancellationNow)

	if job := h.store.snapshot(); job.Status != withdrawalPrefix+jobFailed || job.FinishedAt == nil {
		t.Fatalf("job = %#v", job)
	}
	assertOneWithdrawalStaffMail(t, h)
	assertContainsAll(t, h.mailer.staff[0].Body, "Renewal: NOT confirmed as stopped")
}

func TestStaleWithdrawalStillGoesToStaff(t *testing.T) {
	action := newWithdrawalAction(testPaymentID)
	action.ReceivedAt = cancellationNow.Add(-staleDeclarationAge - time.Hour)
	h := newCancellationHarness(action, sourceWithPayment(renewingContract("sub_1", "stripe")))
	h.mailer.staffErr = errors.New("smtp down")

	h.runAt(cancellationNow)
	h.mailer.staffErr = nil
	h.runAt(h.store.snapshot().NextAttemptAt)

	if job := h.store.snapshot(); job.Status != withdrawalPrefix+jobStale || job.FinishedAt == nil || len(h.source.finds) != 0 {
		t.Fatalf("job=%#v lookups=%v", job, h.source.finds)
	}
	assertOneWithdrawalStaffMail(t, h)
}

func TestWithdrawalCustomerMailRetryDoesNotResendStaff(t *testing.T) {
	h := newCancellationHarness(newWithdrawalAction(testPaymentID), sourceWithPayment(renewingContract("sub_1", "stripe")))
	h.mailer.customerErr = errors.New("smtp down")
	h.runAt(cancellationNow)
	h.mailer.customerErr = nil

	h.runAt(h.store.snapshot().NextAttemptAt)

	if len(h.mailer.staff) != 1 || len(h.mailer.customer) != 1 || len(h.source.cancelCalls) != 1 {
		t.Fatalf("mails=%v cancels=%v", h.mailer.order, h.source.cancelCalls)
	}
}

func TestWithdrawalStaffMail(t *testing.T) {
	action := newWithdrawalAction("my subscription\nStatus: done")
	action.Scope = "the add-on"
	action.ReceivedAt = time.Date(2026, 12, 27, 22, 19, 42, 0, time.UTC)
	coverage := lookupCoverage{NotSearched: []string{"another place"}}

	email := withdrawalStaffEmail(action, LegalCancellationJob{Status: withdrawalPrefix + jobManualReview}, cancellationResult{}, coverage)

	assertContainsAll(t, email.Subject, "ACTION REQUIRED: withdrawal, refund deadline 2027-01-10")
	assertContainsAll(t, email.Body, "Withdrawal processing for LA-cancel", "  | Status: done", "  | the add-on",
		"did not verify the submitter's identity", "invoices up to 3 days old", "payment provider's dashboard",
		"Nothing is refunded automatically", "right of withdrawal", "compensation", "one-off purchases",
		legacyBazaarProGap, "another place")
	assertContainsNone(t, email.Body, "Termination type", "Requested end", "Cancellation processing")
}

func TestWithdrawalRefundDeadlineUsesGermanTime(t *testing.T) {
	tests := map[time.Time]string{
		time.Date(2026, 12, 27, 22, 59, 59, 0, time.UTC): "2027-01-10",
		time.Date(2026, 12, 27, 23, 0, 0, 0, time.UTC):   "2027-01-11",
		time.Date(2026, 7, 1, 22, 0, 0, 0, time.UTC):     "2026-07-16",
	}
	for receivedAt, want := range tests {
		if got := withdrawalRefundDeadline(&LegalAction{ReceivedAt: receivedAt}); got != want {
			t.Errorf("received %v: deadline %s, want %s", receivedAt, got, want)
		}
	}
}

func TestWithdrawalCustomerMailPromisesNothing(t *testing.T) {
	cancelled := renewingContract("sub_1", "stripe")
	cancelled.State = contractCancelled
	other := renewingContract("sub_2", "paypal")
	other.State = contractEnding
	result := cancellationResult{Contracts: []Contract{cancelled, other}}
	tests := map[string][]string{
		"en": {"stopped the automatic renewal", "Premium (SkyCofl, Stripe)", "including any refund, separately"},
		"de": {"automatische Verlängerung", "Premium (SkyCofl, Stripe)", "etwaigen Erstattung"},
	}
	for language, want := range tests {
		action := newWithdrawalAction(testPaymentID)
		action.Language = language
		email := withdrawalCustomerEmail(action, result)
		assertContainsAll(t, email.Body, append(want, action.Reference)...)
		assertContainsNone(t, email.Body, "PayPal", "resume", "fortsetzen", "valid", "wirksam", "will refund", "erstatten", testPaymentID, "%!")
	}
}

func TestQueueExistingAsksForRecentWithdrawalsAndSurvivesErrors(t *testing.T) {
	h := waitingHarness(t)
	h.store.queueErr = errors.New("database down")

	h.worker.queueExisting(cancellationNow)

	if !h.store.queuedSince.Equal(cancellationNow.Add(-staleDeclarationAge)) {
		t.Fatalf("withdrawals since %v", h.store.queuedSince)
	}
	if !h.store.snapshot().NextAttemptAt.Equal(cancellationNow) {
		t.Fatal("a failed backfill must not prevent the recheck")
	}
}

func TestBackfillRepeatsHourlyAndTheRecheckRunsOncePerStart(t *testing.T) {
	h := waitingHarness(t)
	down := errors.New("database down")
	steps := []struct {
		queueErr, recheckErr error
		wantNext             time.Duration
		wantRechecks         int
	}{
		{nil, down, requeueDelay, 1},
		{down, nil, requeueDelay, 2},
		{nil, nil, time.Hour, 2},
		{down, nil, requeueDelay, 2},
	}
	for index, step := range steps {
		h.store.queueErr, h.store.recheckErr = step.queueErr, step.recheckErr
		if next := h.worker.queueExisting(cancellationNow); next != step.wantNext || h.store.rechecks != step.wantRechecks {
			t.Fatalf("step %d: next=%v rechecks=%d", index, next, h.store.rechecks)
		}
	}
}

func TestBackfilledWithdrawalIsOnlyListedForStaff(t *testing.T) {
	for _, text := range []string{testPaymentID, "sub_1ABCDEFGHIJK"} {
		h := newCancellationHarness(newWithdrawalAction(text), sourceWithPayment(renewingContract("sub_1ABCDEFGHIJK", "stripe")))
		h.store.job.Status = jobWithdrawalReview

		h.runAt(cancellationNow)

		if job := h.store.snapshot(); job.Status != withdrawalPrefix+jobManualReview || h.source.paymentIDCalls != 0 || len(h.source.cancelCalls) != 0 {
			t.Fatalf("status=%s checks=%d cancels=%v", job.Status, h.source.paymentIDCalls, h.source.cancelCalls)
		}
		assertOneWithdrawalStaffMail(t, h)
		assertContainsAll(t, h.mailer.staff[0].Body, "subscription sub_1ABCDEFGHIJK")
	}
}

// An old pod finishes the job during the lookup and the backfill of another
// pod reopens it: the job must be looked up, not finished without contracts.
func TestWithdrawalReopenedDuringItsLookupIsNotFinished(t *testing.T) {
	h := newCancellationHarness(newWithdrawalAction(testPaymentID), sourceWithPayment(renewingContract("sub_1", "stripe")))
	h.source.onPaymentIDs = func() { _ = h.store.FinishLegalCancellation(7, cancellationNow) }
	h.store.onLoad = func() { h.store.job.Status, h.store.job.FinishedAt = jobWithdrawalReview, nil }

	h.runAt(cancellationNow)

	if job := h.store.snapshot(); job.FinishedAt != nil || len(h.mailer.order) != 0 || len(h.source.cancelCalls) != 0 {
		t.Fatalf("job=%#v mails=%v", job, h.mailer.order)
	}
	h.runAt(cancellationNow)
	assertOneWithdrawalStaffMail(t, h)
}

func TestProvenCancellationDoesNotWaitForTheReceipt(t *testing.T) {
	h := newCancellationHarness(namingAction(testPaymentID), sourceWithPayment(renewingContract("sub_1", "stripe")))
	h.store.receiptSent = false

	h.runAt(cancellationNow)

	if job := h.store.snapshot(); job.Status != jobDone || len(h.source.cancelCalls) != 1 {
		t.Fatalf("status=%s cancels=%v", job.Status, h.source.cancelCalls)
	}
}

func TestConfirmationDuringTheRecheckRestartsTheAttempts(t *testing.T) {
	h := waitingHarness(t)
	h.store.job.AttemptCount = cancellationMaxAttempts
	at := cancellationNow.Add(time.Hour)
	h.worker.queueExisting(at)
	h.source.onPaymentIDs = func() {
		if decided, _ := h.store.DecideLegalCancellation(*h.store.snapshot().TokenHash, jobConfirmed, `["c1"]`, at); !decided {
			t.Error("decision not stored")
		}
	}
	h.source.cancelErrs["sub_1"] = errSubscriptionBusy

	h.runAt(at)

	if job := h.store.snapshot(); job.Status != jobProcessing || !job.NextAttemptAt.Equal(at.Add(receiptRetryDelay(1))) {
		t.Fatalf("status=%s next=%v", job.Status, job.NextAttemptAt)
	}
}

func TestCrashAfterACancelIsReportedAsCancelled(t *testing.T) {
	h := newCancellationHarness(newWithdrawalAction(testPaymentID), sourceWithPayment(renewingContract("sub_1", "stripe")))
	var beforeCancel LegalCancellationJob
	h.source.onCancel = func() { beforeCancel = h.store.snapshot() }
	h.runAt(cancellationNow)

	h.store.job = beforeCancel
	h.mailer.customer = nil
	h.runAt(cancellationNow.Add(cancellationLease + time.Second))

	if job := h.store.snapshot(); job.Status != withdrawalPrefix+jobDone || len(h.source.cancelCalls) != 1 || len(h.mailer.customer) != 1 {
		t.Fatalf("status=%s cancels=%v mails=%v", job.Status, h.source.cancelCalls, h.mailer.order)
	}
}

func TestNothingIsCancelledWithoutTheStoredIntent(t *testing.T) {
	h := newCancellationHarness(namingAction(testPaymentID), sourceWithPayment(renewingContract("sub_1", "stripe")))
	h.store.progressErr = errors.New("database down")
	at := cancellationNow
	for range cancellationMaxAttempts + 1 {
		h.runAt(at)
		at = h.store.snapshot().NextAttemptAt
	}
	if job := h.store.snapshot(); job.Status != jobProcessing || len(h.source.cancelCalls) != 0 {
		t.Fatalf("status=%s cancels=%v", job.Status, h.source.cancelCalls)
	}
	h.store.progressErr = nil

	h.runAt(at)

	if job := h.store.snapshot(); job.Status != jobDone || len(h.source.cancelCalls) != 1 {
		t.Fatalf("status=%s cancels=%v", job.Status, h.source.cancelCalls)
	}
}

func TestNamedContractLeavesAResumedContractAlone(t *testing.T) {
	ending := renewingContract("sub_2", "stripe")
	ending.Product = "Other plan"
	ending.Status, ending.EndsAt = "cancelled", ending.RenewsAt
	h := newCancellationHarness(namingAction(testPaymentID), sourceWithPayment(renewingContract("sub_1", "stripe"), ending))
	h.source.onPaymentIDs = func() { h.source.contracts[1].Status, h.source.contracts[1].EndsAt = "active", nil }

	h.runAt(cancellationNow)

	if job := h.store.snapshot(); job.Status != jobDone || !slices.Equal(h.source.cancelCalls, []string{"acct-9137/sub_1"}) {
		t.Fatalf("status=%s cancels=%v", job.Status, h.source.cancelCalls)
	}
	assertContainsNone(t, h.mailer.customer[0].Body, "Other plan", "already cancelled")
}

func TestFailedPaymentCheckIsRetried(t *testing.T) {
	source := sourceWithPayment(renewingContract("sub_1", "stripe"))
	source.paymentIDsErr = &upstreamStatusError{service: "payments", status: 502}
	h := newCancellationHarness(namingAction(testPaymentID), source)
	h.runAt(cancellationNow)
	if job := h.store.snapshot(); job.Status != jobPending || len(h.mailer.order) != 0 {
		t.Fatalf("status=%s mails=%v", job.Status, h.mailer.order)
	}
	source.paymentIDsErr = nil

	h.runAt(h.store.snapshot().NextAttemptAt)

	if job := h.store.snapshot(); job.Status != jobDone || len(source.cancelCalls) != 1 {
		t.Fatalf("status=%s cancels=%v", job.Status, source.cancelCalls)
	}
}

func TestPaymentCheckThatKeepsFailingCountsAsNoMatch(t *testing.T) {
	for want, action := range map[string]*LegalAction{
		jobAwaitingConfirmation:            namingAction(testPaymentID),
		withdrawalPrefix + jobManualReview: newWithdrawalAction(testPaymentID),
	} {
		source := sourceWithPayment(renewingContract("sub_1", "stripe"))
		source.paymentIDsErr = &upstreamStatusError{service: "payments", status: 502}
		h := newCancellationHarness(action, source)
		at := cancellationNow
		for range paymentCheckAttempts {
			h.runAt(at)
			at = h.store.snapshot().NextAttemptAt
		}

		if job := h.store.snapshot(); job.Status != want || source.paymentIDCalls != paymentCheckAttempts || len(source.cancelCalls) != 0 {
			t.Fatalf("status=%s want %s, checks=%d", job.Status, want, source.paymentIDCalls)
		}
		if want == withdrawalPrefix+jobManualReview {
			assertContainsAll(t, h.mailer.staff[0].Body, "Last error: the payment ID check failed: payments answered HTTP 502")
		}
	}
}

func TestDirectProcessingLogsNoPersonalData(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	source := sourceWithPayment(renewingContract("sub_1", "stripe"))
	source.paymentIDsErr = errors.New("GET /api/Subscription/sub_1/invoices?userId=acct-9137 failed")
	action := newWithdrawalAction(testPaymentID)
	h := newCancellationHarness(action, source)

	h.runAt(cancellationNow)

	if !strings.Contains(logs.String(), "payment id check failed") {
		t.Fatalf("the failed check is not logged: %s", logs.String())
	}
	assertContainsNone(t, logs.String(), action.Email, action.Name, testPaymentID, "acct-9137", "sub_1")
}

func TestPaymentsPaymentIDs(t *testing.T) {
	tests := []struct {
		name string
		code int
		body string
		want []string
		ok   bool
	}{
		{"invoices", http.StatusOK, `[{"id":"in_1"},{"id":null},{"id":"12A34567BC890123D"}]`, []string{"in_1", testPaymentID}, true},
		{"none", http.StatusOK, `[]`, nil, true},
		{"not owned", http.StatusBadRequest, `{"Message":"secret detail"}`, nil, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var request string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				request = r.Method + " " + r.URL.String()
				jsonHandler(test.code, test.body)(w, r)
			}))
			defer server.Close()
			source, err := newPaymentsContractSource("sky-payments", server.URL, newUpstreamHTTPClient())
			if err != nil {
				t.Fatal(err)
			}

			ids, err := ContractSources{source}.PaymentIDs(context.Background(), Contract{Source: "sky-payments", Account: "42", ExternalID: "sub_1"})

			if (err == nil) != test.ok || !slices.Equal(ids, test.want) {
				t.Fatalf("ids=%v err=%v", ids, err)
			}
			if err != nil && strings.Contains(err.Error(), "secret detail") {
				t.Fatal("the upstream body must not reach the error")
			}
			if request != "GET /api/Subscription/sub_1/invoices?userId=42" {
				t.Fatalf("request = %s", request)
			}
		})
	}
	if _, err := (ContractSources{}).PaymentIDs(context.Background(), Contract{Source: "gone"}); !errors.Is(err, errUnknownSource) {
		t.Fatalf("err = %v", err)
	}
}

// Payments refused the only call, so an end seen later is not our doing.
func TestBusyRefusalIsNotReportedAsOurCancellation(t *testing.T) {
	h := newCancellationHarness(namingAction(testPaymentID), sourceWithPayment(renewingContract("sub_1", "stripe")))
	h.source.cancelErrs["sub_1"] = errSubscriptionBusy
	h.runAt(cancellationNow)
	h.source.contracts[0].Status, h.source.contracts[0].EndsAt = "cancelled", h.source.contracts[0].RenewsAt

	h.runAt(h.store.snapshot().NextAttemptAt)

	if contract := h.result(t).Contracts[0]; contract.State != contractEnding || len(h.source.cancelCalls) != 1 {
		t.Fatalf("contract=%#v cancels=%v", contract, h.source.cancelCalls)
	}
}

// Another worker gave up on the job and staff took over while this one waited.
func TestNothingIsCancelledForAJobThatWasHandedOn(t *testing.T) {
	h := newCancellationHarness(namingAction(testPaymentID), sourceWithPayment(renewingContract("sub_1", "stripe")))
	found, err := json.Marshal(activeContracts(h.source.contracts, cancellationNow))
	if err != nil {
		t.Fatal(err)
	}
	stale := LegalCancellationJob{ID: 1, Status: jobProcessing, Selected: `["c1"]`, Contracts: string(found)}
	h.store.job.Status = jobFailed

	h.worker.execute(context.Background(), cancellationNow, &stale, namingAction(testPaymentID))

	if len(h.source.cancelCalls) != 0 {
		t.Fatalf("cancels=%v", h.source.cancelCalls)
	}
}
