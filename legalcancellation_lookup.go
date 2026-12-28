package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

// lookup finds the contracts of the submitted address and moves the job to
// confirmed (the declaration names the contract by a payment id), not_found,
// awaiting_confirmation, or (nothing the owner could select) done. A
// withdrawal without such an id goes to staff: nobody is asked to confirm it.
// Without a proof, the receipt has to be the customer's first mail.
func (w *LegalCancellationWorker) lookup(ctx context.Context, now time.Time, job *LegalCancellationJob, action *LegalAction) bool {
	found, err := w.sources.FindContracts(ctx, action.Email)
	if err != nil {
		return w.handleLookupError(now, job, err)
	}
	contracts := activeContracts(found, now)
	encoded, err := json.Marshal(contracts)
	if err != nil {
		w.scheduleRetry(now, *job)
		return false
	}
	contractID, checkErr := w.namedContract(ctx, *job, action, contracts)
	if contractID != "" {
		return w.confirmDirectly(now, job, string(encoded), contractID)
	}
	retryCheck := checkErr != nil && job.AttemptCount < paymentCheckAttempts
	if retryCheck || w.waitsForReceipt(*job) {
		w.scheduleRetry(now, *job)
		return false
	}
	if isWithdrawal(action) {
		result := cancellationResult{Outcome: jobManualReview, Contracts: contracts, LastError: describeCheckError(checkErr)}
		return w.transitionWithoutConfirmation(now, job, result, string(encoded))
	}
	if len(contracts) == 0 {
		return w.transition(now, job, cancellationChange{Status: jobNotFound})
	}
	if !anySelectable(contracts) {
		result := cancellationResult{Outcome: jobOutcome(contracts), Contracts: contracts}
		return w.transitionWithoutConfirmation(now, job, result, string(encoded))
	}
	expiresAt := now.Add(confirmationTokenTTL)
	fallbackAt := staffFallbackTime(now, contracts)
	return w.transition(now, job, cancellationChange{
		Status:          jobAwaitingConfirmation,
		Contracts:       string(encoded),
		TokenExpiresAt:  &expiresAt,
		StaffFallbackAt: &fallbackAt,
	})
}

// waitsForReceipt reports a cancellation whose receipt is still undelivered.
// Withdrawals never wait: their job tells staff the refund deadline.
func (w *LegalCancellationWorker) waitsForReceipt(job LegalCancellationJob) bool {
	if job.Status != jobPending {
		return false
	}
	sent, err := w.store.LegalReceiptSent(job.LegalActionReference)
	if err != nil {
		slog.Error("reading the receipt state failed", "job_id", job.ID)
		return true
	}
	return !sent
}

func describeCheckError(err error) string {
	if err == nil {
		return ""
	}
	return "the payment ID check failed: " + describeUpstreamError(err)
}

// transitionWithoutConfirmation reports contracts the owner cannot select
// (already ending, Google Play) directly: there is nothing to confirm. Google
// Play subscriptions make it manual_review: staff cancel them in the Play
// Console. Withdrawals are always manual_review.
func (w *LegalCancellationWorker) transitionWithoutConfirmation(now time.Time, job *LegalCancellationJob, result cancellationResult, contracts string) bool {
	encoded, err := json.Marshal(result)
	if err != nil {
		w.scheduleRetry(now, *job)
		return false
	}
	completedAt := time.Now().UTC()
	return w.transition(now, job, cancellationChange{
		Status: result.Outcome, Contracts: contracts, Result: string(encoded), CompletedAt: &completedAt,
	})
}

// handleLookupError retries transient failures; after the last attempt the
// job goes to staff without any customer mail. Attempts made while the receipt
// is undelivered do not count: its delivery restarts them.
func (w *LegalCancellationWorker) handleLookupError(now time.Time, job *LegalCancellationJob, err error) bool {
	legalCancellationFailures.WithLabelValues(stageUpstream).Inc()
	attrs := append([]any{"job_id", job.ID, "attempt", job.AttemptCount}, upstreamErrorKind(err)...)
	slog.Error("legal cancellation contract lookup failed", attrs...)
	if job.AttemptCount < cancellationMaxAttempts || w.waitsForReceipt(*job) {
		w.scheduleRetry(now, *job)
		return false
	}
	result, _ := json.Marshal(cancellationResult{Outcome: jobLookupFailed, LastError: describeUpstreamError(err)})
	return w.transition(now, job, cancellationChange{Status: jobLookupFailed, Result: string(result)})
}

// activeContracts drops expired, ended and never completed subscriptions,
// numbers the rest ("c1", "c2", ...) and sets their state.
func activeContracts(found []Contract, now time.Time) []Contract {
	var active []Contract
	for _, contract := range found {
		state := lookupState(contract, now)
		if state == "" {
			continue
		}
		contract.State = state
		contract.ID = "c" + strconv.Itoa(len(active)+1)
		active = append(active, contract)
	}
	return active
}

// lookupState is the state shown before the owner decides, "" for inactive.
func lookupState(contract Contract, now time.Time) string {
	switch classifySubscription(contract, now) {
	case stateRenewing:
		if isGooglePlay(contract) {
			return contractGooglePlay
		}
		return contractRenewing
	case stateEnding:
		return contractEnding
	case stateSuspended:
		return contractManualReview
	}
	return ""
}

// selectableAtLookup reports whether the owner can choose the contract for
// cancellation: renewing ones, and suspended ones staff then handle.
func selectableAtLookup(contract Contract) bool {
	return contract.State == contractRenewing || contract.State == contractManualReview
}

func anySelectable(contracts []Contract) bool {
	for _, contract := range contracts {
		if selectableAtLookup(contract) {
			return true
		}
	}
	return false
}

// staffFallbackTime is when staff are asked to process an unconfirmed
// declaration: 72 hours after the lookup, or 24 hours before the earliest
// renewal of a contract the owner could cancel if that is sooner.
func staffFallbackTime(now time.Time, contracts []Contract) time.Time {
	fallback := now.Add(staffFallbackDelay)
	for _, contract := range contracts {
		if contract.State != contractRenewing || contract.RenewsAt == nil {
			continue
		}
		if beforeRenewal := contract.RenewsAt.Add(-staffFallbackMargin); beforeRenewal.Before(fallback) {
			fallback = beforeRenewal
		}
	}
	return fallback
}

// deliverAwaiting sends the staff notice and the confirmation mail, then the
// staff fallback when due, and expires the job with its link.
func (w *LegalCancellationWorker) deliverAwaiting(now time.Time, job LegalCancellationJob, action *LegalAction) {
	contracts, err := decodeContracts(job.Contracts)
	if err != nil {
		slog.Error("decoding legal cancellation contracts failed", "job_id", job.ID)
		w.scheduleRetry(now, job)
		return
	}
	staffNotice := awaitingStaffEmail(action, job, contracts, confirmationFallback(now, job))
	if !w.sendStaff(job, mailStaffNotice, job.StaffNoticeSentAt, staffNotice) {
		w.scheduleRetry(now, job)
		return
	}
	if job.CustomerNoticeSentAt == nil && !w.sendConfirmation(now, &job, action, contracts) {
		w.scheduleRetry(now, job)
		return
	}
	if !w.sendFallbackIfDue(now, job, action, contracts) {
		w.scheduleRetry(now, job)
		return
	}
	w.awaitNextEvent(now, job)
}

// sendFallbackIfDue sends the staff fallback once it is due and the job
// still awaits confirmation: the stored status is read again right before,
// so no fallback goes out after a confirmation or rejection. It reports
// false only when sending failed.
func (w *LegalCancellationWorker) sendFallbackIfDue(now time.Time, job LegalCancellationJob, action *LegalAction, contracts []Contract) bool {
	if !fallbackDue(job, now) {
		return true
	}
	stored, err := w.store.LoadLegalCancellationJob(job.ID)
	if err != nil {
		slog.Error("re-reading legal cancellation before the staff fallback failed", "job_id", job.ID)
		return false
	}
	if stored.Status != jobAwaitingConfirmation || stored.StaffFallbackSentAt != nil {
		return true
	}
	return w.sendStaff(job, mailStaffFallback, nil, fallbackStaffEmail(action, job, contracts))
}

// confirmationFallback is the staff fallback time for a confirmation mail
// sent now: never sooner than staffFallbackMinDelay after the mail, so the
// owner has time to answer, else the time chosen at lookup.
func confirmationFallback(now time.Time, job LegalCancellationJob) time.Time {
	earliest := now.Add(staffFallbackMinDelay)
	if job.StaffFallbackAt == nil || job.StaffFallbackAt.Before(earliest) {
		return earliest
	}
	return *job.StaffFallbackAt
}

func fallbackDue(job LegalCancellationJob, now time.Time) bool {
	return job.StaffFallbackSentAt == nil && job.StaffFallbackAt != nil && !now.Before(*job.StaffFallbackAt)
}

// sendConfirmation stores a fresh token's hash, then mails the token. A
// retry after a failed mail replaces the token, since only its hash is kept.
// The staff fallback time is fixed together with the token (see
// confirmationFallback).
func (w *LegalCancellationWorker) sendConfirmation(now time.Time, job *LegalCancellationJob, action *LegalAction, contracts []Contract) bool {
	token, hash, err := newConfirmationToken()
	if err != nil {
		slog.Error("creating confirmation token failed", "job_id", job.ID)
		return false
	}
	fallbackAt := confirmationFallback(now, *job)
	stored, err := w.store.SetLegalCancellationToken(job.ID, hash, fallbackAt)
	if err != nil || !stored {
		slog.Error("storing confirmation token failed or the job was decided meanwhile", "job_id", job.ID)
		return false
	}
	job.StaffFallbackAt = &fallbackAt
	link := confirmationLink(w.confirmBaseURL, action.Language, token)
	email := confirmationCustomerEmail(action, *job, contracts, link, hash)
	return w.sendCustomer(*job, action, mailCustomerNotice, nil, email)
}

// awaitNextEvent sleeps until the staff fallback or the link's expiry.
func (w *LegalCancellationWorker) awaitNextEvent(now time.Time, job LegalCancellationJob) {
	if job.TokenExpiresAt != nil && !now.Before(*job.TokenExpiresAt) {
		w.expire(now, job)
		return
	}
	if fallbackPending(job, now) {
		w.schedule(job, *job.StaffFallbackAt)
		return
	}
	w.schedule(job, *job.TokenExpiresAt)
}

// expire ends a job whose link expired unused. A decision that arrived
// meanwhile wins: the job is released to be processed at once.
func (w *LegalCancellationWorker) expire(now time.Time, job LegalCancellationJob) {
	finishedAt := time.Now().UTC()
	if w.transition(now, &job, cancellationChange{Status: jobExpired, FinishedAt: &finishedAt}) && job.Status != jobExpired {
		w.schedule(job, now)
	}
}

// fallbackPending reports a staff fallback that is still to come; one that
// was due has just been sent by deliverAwaiting.
func fallbackPending(job LegalCancellationJob, now time.Time) bool {
	return job.StaffFallbackSentAt == nil && job.StaffFallbackAt != nil && now.Before(*job.StaffFallbackAt)
}

// confirmationLink puts the token in the fragment, which browsers never send
// to servers, so it stays out of access logs and referrers.
func confirmationLink(baseURL, language, token string) string {
	path := "/cancel-contract/confirm#t="
	if language == "de" {
		path = "/de/cancel-contract/confirm#t="
	}
	return strings.TrimRight(baseURL, "/") + path + token
}

// ConfirmBaseURLFromEnv is the site serving the confirmation page.
func ConfirmBaseURLFromEnv(value string) string {
	value = strings.TrimSpace(value)
	if !validBaseURL(value) {
		return defaultConfirmOrigin
	}
	return value
}
