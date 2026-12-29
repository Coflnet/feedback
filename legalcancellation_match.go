package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"
)

// minPaymentIDLength keeps short order numbers from counting as proof.
const minPaymentIDLength = 12

// paymentIDCandidates returns the parts of the submitted contract text that
// could be a provider's payment or subscription id. Only ids nobody can guess
// count: numeric ones (Lemon Squeezy) are sequential and never qualify.
func paymentIDCandidates(text string) []string {
	parts := strings.FieldsFunc(text, func(r rune) bool { return !isPaymentIDRune(r) })
	var candidates []string
	for _, part := range parts {
		if looksLikePaymentID(part) {
			candidates = append(candidates, part)
		}
	}
	return candidates
}

func isPaymentIDRune(r rune) bool {
	return isASCIILetter(r) || isASCIIDigit(r) || r == '-' || r == '_'
}

func isASCIILetter(r rune) bool { return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') }

func isASCIIDigit(r rune) bool { return r >= '0' && r <= '9' }

func looksLikePaymentID(part string) bool {
	return len(part) >= minPaymentIDLength &&
		strings.ContainsFunc(part, isASCIILetter) && strings.ContainsFunc(part, isASCIIDigit)
}

// onlyRenewingContract returns the renewing contract when nothing else could
// be selected for cancellation.
func onlyRenewingContract(contracts []Contract) (Contract, bool) {
	var only Contract
	count := 0
	for _, contract := range contracts {
		if selectableAtLookup(contract) {
			only = contract
			count++
		}
	}
	return only, count == 1 && only.State == contractRenewing
}

// namedContract returns the id of the contract the declaration identifies by
// a payment or subscription id of its own, "" when there is none.
func (w *LegalCancellationWorker) namedContract(ctx context.Context, job LegalCancellationJob, action *LegalAction, contracts []Contract) (string, error) {
	// A withdrawal limited to part of the contract needs staff.
	if job.Status == jobWithdrawalReview || strings.TrimSpace(action.Scope) != "" {
		return "", nil
	}
	contract, ok := onlyRenewingContract(contracts)
	candidates := paymentIDCandidates(action.ContractIdentifier)
	if !ok || len(candidates) == 0 {
		return "", nil
	}
	if containsAnyFold(candidates, contract.ExternalID) {
		return contract.ID, nil
	}
	paymentIDs, err := w.sources.PaymentIDs(ctx, contract)
	if err != nil {
		legalCancellationFailures.WithLabelValues(stageUpstream).Inc()
		attrs := append([]any{"job_id", job.ID}, upstreamErrorKind(err)...)
		slog.Error("legal cancellation payment id check failed", attrs...)
		return "", err
	}
	if !containsAnyFold(candidates, paymentIDs...) {
		return "", nil
	}
	return contract.ID, nil
}

func containsAnyFold(candidates []string, ids ...string) bool {
	for _, id := range ids {
		for _, candidate := range candidates {
			if strings.EqualFold(candidate, id) {
				return true
			}
		}
	}
	return false
}

// confirmDirectly moves the job to confirmed for the named contract without
// an answer of the address owner, so DecidedAt stays empty.
func (w *LegalCancellationWorker) confirmDirectly(now time.Time, job *LegalCancellationJob, contracts, contractID string) bool {
	selected, err := json.Marshal([]string{contractID})
	if err != nil {
		w.scheduleRetry(now, *job)
		return false
	}
	change := cancellationChange{Status: jobConfirmed, Contracts: contracts, Selected: string(selected)}
	if job.Status == jobAwaitingConfirmation {
		// The service waits for nobody any more: the pending gauge counts from here.
		change.StaffFallbackAt = &now
	}
	return w.transition(now, job, change)
}

// recheckAwaiting confirms a waiting job whose declaration names the contract
// after all, e.g. because the check failed at lookup. From the time staff are
// asked to process it, it is theirs, even if recording that mail failed:
// cancelling later could undo what they agreed with the customer. It returns
// false when the job was rescheduled.
func (w *LegalCancellationWorker) recheckAwaiting(ctx context.Context, now time.Time, job *LegalCancellationJob, action *LegalAction) bool {
	if job.CustomerNoticeSentAt == nil || !fallbackPending(*job, now) {
		return true
	}
	contracts, err := decodeContracts(job.Contracts)
	if err != nil {
		return true // deliverAwaiting reports and retries it
	}
	contractID, err := w.namedContract(ctx, *job, action, contracts)
	if err != nil || contractID == "" {
		return true
	}
	return w.confirmDirectly(now, job, "", contractID) && w.execute(ctx, now, job, action)
}

// queueExisting first runs when no old pod is left and returns when to run
// again. Withdrawals without a usable job get one each time; jobs waiting for
// the address owner are queued for a new check once per start.
func (w *LegalCancellationWorker) queueExisting(now time.Time) time.Duration {
	if !w.rechecked {
		w.rechecked = w.recheckWaiting(now)
	}
	queued, err := w.store.QueueMissingWithdrawals(now.Add(-staleDeclarationAge), now)
	if err != nil {
		slog.Error("queueing withdrawals without a job failed")
		return requeueDelay
	}
	slog.Info("queued existing withdrawals", "count", queued)
	if !w.rechecked {
		return requeueDelay
	}
	return requeueInterval
}

func (w *LegalCancellationWorker) recheckWaiting(now time.Time) bool {
	rechecks, err := w.store.RecheckAwaitingCancellations(now)
	if err != nil {
		slog.Error("queueing waiting legal cancellations for a new check failed")
		return false
	}
	slog.Info("queued waiting legal cancellations for a new check", "count", rechecks)
	return true
}
