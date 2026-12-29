package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"
)

// Contract states, shown in the mails and by the API.
const (
	contractRenewing     = "renewing"      // renews; not cancelled (yet)
	contractEnding       = "ending"        // was already cancelled (or ended), ends at EndsAt
	contractCancelled    = "cancelled"     // cancelled by us at period end, ends at EndsAt
	contractGooglePlay   = "googleplay"    // renewing in Google Play: the customer must cancel there
	contractManualReview = "manual_review" // staff process it
	contractFailed       = "failed"        // automatic cancellation failed: staff process it
)

// Reasons attached to a contract, explained in the staff mails.
const (
	reasonRequestedDate    = "requested_date"
	reasonSuspended        = "suspended_subscription"
	reasonNotListed        = "not_listed"
	reasonCancelRejected   = "cancel_rejected"
	reasonRetriesExhausted = "retries_exhausted"
	reasonNotSelected      = "not_selected"
	reasonEnded            = "ended"      // the contract ended before it was processed
	reasonGooglePlay       = "googleplay" // staff cancel it in the Play Console
	reasonResumed          = "resumed"    // was ending at lookup, renews again: never selected, so not cancelled
	// reasonCancelRequested marks a contract whose cancel call was about to be
	// made; when a retry finds it ending, it reports it as cancelled.
	reasonCancelRequested = "cancel_requested"
)

const googlePlayProvider = "googleplay"

var (
	errCancellationUnconfirmed = errors.New("cancellation not visible after cancelling")
	errProgressNotSaved        = errors.New("cancellation progress not saved")
	errJobMoved                = errors.New("legal cancellation job has another status")
)

// cancellationResult is the outcome persisted in the job, so every resend of
// the mails renders the same text. Processed marks contracts already decided,
// so a retry continues where the previous attempt stopped.
type cancellationResult struct {
	Outcome   string     `json:"outcome"`
	LastError string     `json:"lastError,omitempty"`
	Contracts []Contract `json:"contracts,omitempty"`
}

type subscriptionState int

const (
	stateInactive subscriptionState = iota
	stateRenewing
	stateEnding
	stateSuspended
)

// classifySubscription maps a Payments UserSubscription onto what the
// cancellation needs. Payments normalises every provider to the Lemon Squeezy
// vocabulary (SubscriptionService.Stripe.cs StripeStatus, .PayPal.cs
// ApplyPayPalState, .GooglePlay.cs state mapping):
//
//   - "active", "on_trial" with EndsAt null: renewing. Cancelling at period
//     end stops the renewal (DELETE /api/Subscription/cancel).
//   - "cancelled" with EndsAt in the future: already terminated, access until
//     EndsAt. Every provider sets EndsAt when it reports "cancelled" (Stripe
//     cancel_at/period end, PayPal paid access expiry, Lemon Squeezy ends_at,
//     Google Play expiry), and a successful cancel always leaves this state.
//   - "expired", "pending" (checkout never completed), or any status whose
//     EndsAt is in the past: inactive, no contract to terminate.
//   - "past_due", "paused", "unpaid", "cancelled" without EndsAt, a renewing
//     status with EndsAt set, or an unknown status: suspended, staff decide.
//     Stripe's StripeStatus reports "cancelled" only for active/trialing
//     subscriptions, so cancelling a past_due one sets cancel_at_period_end at
//     Stripe but Payments still answers 400 ("did not confirm").
//
// Google Play subscriptions are classified the same way, but Payments refuses
// to cancel them (ApiException "Managed in Google Play", HTTP 400): the buyer
// must cancel in Google Play.
func classifySubscription(contract Contract, now time.Time) subscriptionState {
	if contract.Status == "expired" || contract.Status == "pending" {
		return stateInactive
	}
	if contract.EndsAt != nil && !contract.EndsAt.After(now) {
		return stateInactive
	}
	switch contract.Status {
	case "active", "on_trial":
		if contract.EndsAt == nil {
			return stateRenewing
		}
	case "cancelled":
		if contract.EndsAt != nil {
			return stateEnding
		}
	}
	return stateSuspended
}

func isGooglePlay(contract Contract) bool {
	return strings.EqualFold(contract.Provider, googlePlayProvider)
}

// execute cancels the contracts the owner confirmed or the declaration named.
// The confirmation link proves ownership of the address, a payment id that of
// the contract, so non-resumable providers (PayPal) are cancelled too.
func (w *LegalCancellationWorker) execute(ctx context.Context, now time.Time, job *LegalCancellationJob, action *LegalAction) bool {
	confirmed := job.Status == jobConfirmed || job.Status == jobWithdrawalConfirmed
	if confirmed && !w.transition(now, job, cancellationChange{Status: jobProcessing}) {
		return false
	}
	if job.Status != jobProcessing && job.Status != jobWithdrawalProcessing {
		return true
	}
	contracts, err := executionProgress(*job)
	if err != nil {
		slog.Error("decoding legal cancellation contracts failed", "job_id", job.ID)
		w.scheduleRetry(now, *job)
		return false
	}
	result, err := w.cancelSelected(ctx, *job, action, contracts, now)
	if errors.Is(err, errProgressNotSaved) {
		w.scheduleRetry(now, *job)
		return false
	}
	if err != nil {
		return w.handleExecuteError(now, job, result, err)
	}
	return w.complete(now, job, result)
}

// executionProgress continues from the saved progress, or starts from the
// contracts found. Contracts the owner could select but left unchecked are
// settled as not selected and keep their state; the others (already ending,
// Google Play) are refreshed and reported like selected ones, except when the
// declaration named its contract: it says nothing about the others.
func executionProgress(job LegalCancellationJob) ([]Contract, error) {
	if job.Result != "" {
		result, err := decodeResult(job.Result)
		return result.Contracts, err
	}
	contracts, err := decodeContracts(job.Contracts)
	if err != nil {
		return nil, err
	}
	contracts, err = markUnselected(contracts, job.Selected)
	if job.DecidedAt == nil {
		contracts = settleUnnamed(contracts)
	}
	return contracts, err
}

// Skip unrelated ending contracts. They may have resumed since lookup.
func settleUnnamed(contracts []Contract) []Contract {
	kept := contracts[:0]
	for _, contract := range contracts {
		if contract.State == contractEnding {
			continue
		}
		if contract.State == contractGooglePlay {
			contract = settled(contract, contractGooglePlay, reasonNotSelected)
		}
		kept = append(kept, contract)
	}
	return kept
}

// markUnselected settles the contracts the owner could select but left
// unchecked; selected is the job's JSON list of chosen ids.
func markUnselected(contracts []Contract, selected string) ([]Contract, error) {
	var ids []string
	if err := json.Unmarshal([]byte(selected), &ids); err != nil {
		return nil, err
	}
	for index, contract := range contracts {
		if selectableAtLookup(contract) && !containsString(ids, contract.ID) {
			contracts[index].Reason = reasonNotSelected
			contracts[index].Processed = true
		}
	}
	return contracts, nil
}

// cancelSelected processes the contracts in order; on an error it returns
// what was done so far together with it.
func (w *LegalCancellationWorker) cancelSelected(ctx context.Context, job LegalCancellationJob, action *LegalAction, contracts []Contract, now time.Time) (cancellationResult, error) {
	for index := range contracts {
		if contracts[index].Processed {
			continue
		}
		decided, err := w.decideContract(ctx, action, contracts[index], now)
		contracts[index] = decided
		if err == nil && !decided.Processed {
			err = w.cancelRecorded(ctx, job, contracts, index, now)
		}
		if err != nil {
			return cancellationResult{Contracts: contracts}, err
		}
	}
	return cancellationResult{Outcome: jobOutcome(contracts), Contracts: contracts}, nil
}

// cancelRecorded stores that the contract is about to be cancelled, then
// cancels it: a retry after a crash or a lost response must report it as
// cancelled by us, not as already ending. A busy subscription was not touched,
// so the mark of this call is taken back.
func (w *LegalCancellationWorker) cancelRecorded(ctx context.Context, job LegalCancellationJob, contracts []Contract, index int, now time.Time) error {
	previousReason := contracts[index].Reason
	contracts[index].Reason = reasonCancelRequested
	if err := w.saveProgress(job, cancellationResult{Contracts: contracts}); err != nil {
		return errProgressNotSaved
	}
	updated, err := w.cancel(ctx, contracts[index], now)
	if errors.Is(err, errSubscriptionBusy) {
		updated.Reason = previousReason
	}
	contracts[index] = updated
	return err
}

// decideContract settles one contract from its current state; one it leaves
// unprocessed is to be cancelled.
func (w *LegalCancellationWorker) decideContract(ctx context.Context, action *LegalAction, contract Contract, now time.Time) (Contract, error) {
	current, found, err := w.sources.Refresh(ctx, contract)
	if err != nil {
		return contract, err
	}
	if !found {
		return settled(contract, contractManualReview, reasonNotListed), nil
	}
	current = keepIdentity(contract, current)
	state := classifySubscription(current, now)
	switch {
	case state == stateEnding && current.Reason == reasonCancelRequested:
		return settled(current, contractCancelled, ""), nil
	case state == stateEnding:
		return settled(current, contractEnding, ""), nil
	case state == stateInactive:
		return settled(current, contractEnding, reasonEnded), nil
	case state == stateSuspended:
		return settled(current, contractManualReview, reasonSuspended), nil
	case isGooglePlay(current):
		return settled(current, contractGooglePlay, reasonGooglePlay), nil
	case !selectableAtLookup(contract):
		// Only contracts the owner could select may be cancelled here; one that
		// was already ending and was resumed meanwhile goes to staff.
		return settled(current, contractManualReview, reasonResumed), nil
	case requestedAfterPeriodEnd(action, current):
		return settled(current, contractManualReview, reasonRequestedDate), nil
	}
	return current, nil
}

// cancel cancels at period end and reads the resulting end date back.
func (w *LegalCancellationWorker) cancel(ctx context.Context, contract Contract, now time.Time) (Contract, error) {
	err := w.sources.Cancel(ctx, contract)
	if errors.Is(err, errCancelRejected) {
		return settled(contract, contractFailed, reasonCancelRejected), nil
	}
	if err != nil {
		return contract, err
	}
	current, found, err := w.sources.Refresh(ctx, contract)
	if err != nil {
		return contract, err
	}
	if !found || classifySubscription(current, now) != stateEnding {
		return contract, errCancellationUnconfirmed
	}
	return settled(keepIdentity(contract, current), contractCancelled, ""), nil
}

// keepIdentity carries what this service assigned (id, label, progress)
// over to the refreshed upstream state.
func keepIdentity(previous, current Contract) Contract {
	current.ID, current.Service, current.AccountKind = previous.ID, previous.Service, previous.AccountKind
	current.State, current.Reason = previous.State, previous.Reason
	return current
}

func settled(contract Contract, state, reason string) Contract {
	contract.State, contract.Reason, contract.Processed = state, reason, true
	return contract
}

// requestedAfterPeriodEnd reports a specific requested end date later than
// the current period end (in the customer's zone). Ending earlier is not
// possible, so the period end is then the earliest possible date and the
// contract is cancelled; a later date needs staff. Without a known period
// end staff decide as well. Withdrawals have no requested date.
func requestedAfterPeriodEnd(action *LegalAction, contract Contract) bool {
	if isWithdrawal(action) || action.RequestedEnd == "earliest" {
		return false
	}
	requested, err := time.Parse("2006-01-02", action.RequestedEnd)
	if err != nil || contract.RenewsAt == nil {
		return true
	}
	periodEnd := contract.RenewsAt.In(zoneForCheckout(contract.Country, contract.Region).location)
	periodEndDate := time.Date(periodEnd.Year(), periodEnd.Month(), periodEnd.Day(), 0, 0, 0, 0, time.UTC)
	return requested.After(periodEndDate)
}

// jobOutcome: failed if a selected contract failed, manual_review if staff
// must handle one (including Google Play subscriptions, which staff cancel in
// the Play Console), otherwise done.
func jobOutcome(contracts []Contract) string {
	outcome := jobDone
	for _, contract := range contracts {
		if contract.Reason == reasonNotSelected {
			continue
		}
		switch contract.State {
		case contractFailed:
			return jobFailed
		case contractManualReview, contractGooglePlay:
			outcome = jobManualReview
		}
	}
	return outcome
}

// handleExecuteError keeps the progress and retries; after the last attempt
// the unfinished contracts fail and staff take over.
func (w *LegalCancellationWorker) handleExecuteError(now time.Time, job *LegalCancellationJob, partial cancellationResult, err error) bool {
	legalCancellationFailures.WithLabelValues(stageUpstream).Inc()
	attrs := append([]any{"job_id", job.ID, "attempt", job.AttemptCount}, upstreamErrorKind(err)...)
	slog.Error("legal cancellation upstream call failed", attrs...)
	_ = w.saveProgress(*job, partial) // logged there; the retry repeats what is lost
	if job.AttemptCount < cancellationMaxAttempts {
		w.scheduleRetry(now, *job)
		return false
	}
	return w.complete(now, job, failRemaining(partial, err))
}

func failRemaining(partial cancellationResult, err error) cancellationResult {
	for index, contract := range partial.Contracts {
		if !contract.Processed {
			partial.Contracts[index] = settled(contract, contractFailed, reasonRetriesExhausted)
		}
	}
	partial.Outcome = jobOutcome(partial.Contracts)
	partial.LastError = describeUpstreamError(err)
	return partial
}

func (w *LegalCancellationWorker) saveProgress(job LegalCancellationJob, partial cancellationResult) error {
	encoded, err := json.Marshal(partial)
	if err == nil {
		err = w.store.SaveLegalCancellationProgress(job.ID, job.Status, string(encoded))
	}
	if err != nil {
		slog.Error("saving legal cancellation progress failed", "job_id", job.ID)
	}
	return err
}

// complete stores the outcome; the mails are rendered from it.
func (w *LegalCancellationWorker) complete(now time.Time, job *LegalCancellationJob, result cancellationResult) bool {
	encoded, err := json.Marshal(result)
	if err != nil {
		w.scheduleRetry(now, *job)
		return false
	}
	completedAt := time.Now().UTC()
	return w.transition(now, job, cancellationChange{Status: result.Outcome, Result: string(encoded), CompletedAt: &completedAt})
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
