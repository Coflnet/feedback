package main

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
)

const (
	confirmationBodyLimit = 4 * 1024
	maxSelectedContracts  = 50
	// The page polls view every few seconds while a confirmation is processed.
	confirmationRequestsPerToken = 60
	// confirmationMissesTotal caps requests with unknown, expired or
	// malformed tokens; tokens that resolved recently are still served.
	confirmationMissesTotal = 600
	confirmationRateWindow  = time.Minute
	recentTokenTTL          = time.Hour
)

// CancellationConfirmationStore is what the public confirmation endpoints
// need. FindLegalCancellationByToken returns nil for unknown and expired
// tokens alike.
type CancellationConfirmationStore interface {
	FindLegalCancellationByToken(hash string, now time.Time) (*LegalCancellationJob, error)
	LoadLegalAction(string) (*LegalAction, error)
	// DecideLegalCancellation moves an unexpired job awaiting confirmation to
	// status; false means it was decided before (or expired meanwhile).
	DecideLegalCancellation(hash, status, selected string, now time.Time) (bool, error)
}

type cancellationConfirmationHandler struct {
	store    CancellationConfirmationStore
	wake     func()
	now      func() time.Time
	misses   *windowLimiter
	perToken *windowLimiter
	recent   *recentTokens
}

type confirmationRequest struct {
	Token       string   `json:"token"`
	ContractIDs []string `json:"contractIds"`
}

type confirmationView struct {
	Reference  string             `json:"reference"`
	ReceivedAt time.Time          `json:"receivedAt"`
	Language   string             `json:"language"`
	Status     string             `json:"status"`
	Contracts  []contractViewItem `json:"contracts"`
}

// contractViewItem shows a contract without account ids, emails or
// external ids.
type contractViewItem struct {
	ID         string     `json:"id"`
	Service    string     `json:"service"`
	Product    *string    `json:"product"`
	Provider   string     `json:"provider"`
	State      string     `json:"state"`
	RenewsAt   *time.Time `json:"renewsAt"`
	EndsAt     *time.Time `json:"endsAt"`
	Selectable bool       `json:"selectable"`
	// NotSelected marks contracts the owner left unchecked when confirming.
	NotSelected bool `json:"notSelected"`
}

// viewableStatuses are the job statuses a token can show.
var viewableStatuses = map[string]bool{
	jobAwaitingConfirmation: true, jobConfirmed: true, jobProcessing: true, jobDone: true,
	jobRejected: true, jobFailed: true, jobManualReview: true,
}

// registerCancellationConfirmation adds the endpoints the confirmation page
// (coflnet.com/cancel-contract/confirm) calls. CORS comes from the app.
func registerCancellationConfirmation(app *fiber.App, handler *cancellationConfirmationHandler) {
	group := app.Group("/api/legal-action/cancellation", noStore, handler.rateLimit)
	group.Post("/view", handler.view)
	group.Post("/confirm", handler.confirm)
	group.Post("/reject", handler.reject)
}

func newCancellationConfirmationHandler(store CancellationConfirmationStore, wake func()) *cancellationConfirmationHandler {
	return &cancellationConfirmationHandler{
		store:    store,
		wake:     wake,
		now:      func() time.Time { return time.Now().UTC() },
		misses:   newWindowLimiter(confirmationMissesTotal, confirmationRateWindow),
		perToken: newWindowLimiter(confirmationRequestsPerToken, confirmationRateWindow),
		recent:   newRecentTokens(recentTokenTTL),
	}
}

func noStore(c *fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.Next()
}

// rateLimit caps the requests per token, so one page (or one leaked link)
// cannot hammer the database. Requests whose token does not resolve also
// count against a shared miss budget (see findJob): behind the ingress every
// request comes from the same peer address, and a flood of guessed tokens
// (256 random bits, never right) must not lock out valid ones.
func (h *cancellationConfirmationHandler) rateLimit(c *fiber.Ctx) error {
	if !h.perToken.allow(tokenRateKey(c), h.now()) {
		return rateLimited(c)
	}
	return c.Next()
}

func tokenRateKey(c *fiber.Ctx) string {
	var request confirmationRequest
	if len(c.Body()) > confirmationBodyLimit || json.Unmarshal(c.Body(), &request) != nil {
		return "malformed"
	}
	return hashConfirmationToken(request.Token)
}

func rateLimited(c *fiber.Ctx) error {
	return apiError{http.StatusTooManyRequests, "rate_limited"}.send(c)
}

// apiError is a JSON error reply: {"error": code}.
type apiError struct {
	status int
	code   string
}

func (e apiError) send(c *fiber.Ctx) error {
	return c.Status(e.status).JSON(fiber.Map{"error": e.code})
}

var (
	errReplyNotFound        = &apiError{http.StatusNotFound, "not_found"}
	errReplyTooLarge        = &apiError{http.StatusRequestEntityTooLarge, "too_large"}
	errReplyInvalidRequest  = &apiError{http.StatusBadRequest, "invalid_request"}
	errReplyInvalidSelected = &apiError{http.StatusBadRequest, "invalid_selection"}
	errReplyAlreadyDecided  = &apiError{http.StatusConflict, "already_decided"}
	errReplyUnavailable     = &apiError{http.StatusServiceUnavailable, "unavailable"}
	errReplyRateLimited     = &apiError{http.StatusTooManyRequests, "rate_limited"}
)

func parseRequest(c *fiber.Ctx) (confirmationRequest, *apiError) {
	var request confirmationRequest
	if len(c.Body()) > confirmationBodyLimit {
		return request, errReplyTooLarge
	}
	if err := json.Unmarshal(c.Body(), &request); err != nil {
		return request, errReplyInvalidRequest
	}
	return request, nil
}

// findJob parses the request and finds its job: 404 for malformed, unknown
// and expired tokens alike.
func (h *cancellationConfirmationHandler) findJob(c *fiber.Ctx) (confirmationRequest, *LegalCancellationJob, string, *apiError) {
	request, reply := parseRequest(c)
	if reply != nil {
		return request, nil, "", reply
	}
	now := h.now()
	if !wellFormedToken(request.Token) {
		return request, nil, "", h.miss(now)
	}
	hash := hashConfirmationToken(request.Token)
	if !h.recent.known(hash, now) && h.misses.exhausted("all", now) {
		return request, nil, "", errReplyRateLimited
	}
	job, err := h.store.FindLegalCancellationByToken(hash, now)
	if err != nil {
		slog.Error("looking up a cancellation confirmation failed")
		errorsCounter.Inc()
		return request, nil, "", errReplyUnavailable
	}
	if job == nil || !viewableStatuses[job.Status] {
		return request, nil, "", h.miss(now)
	}
	h.recent.remember(hash, now)
	return request, job, hash, nil
}

// miss charges the shared miss budget: 404 within it, 429 beyond.
func (h *cancellationConfirmationHandler) miss(now time.Time) *apiError {
	if !h.misses.allow("all", now) {
		return errReplyRateLimited
	}
	return errReplyNotFound
}

func (h *cancellationConfirmationHandler) view(c *fiber.Ctx) error {
	_, job, _, reply := h.findJob(c)
	if reply != nil {
		return reply.send(c)
	}
	action, err := h.store.LoadLegalAction(job.LegalActionReference)
	if err != nil {
		slog.Error("loading legal action for a cancellation confirmation failed", "job_id", job.ID)
		errorsCounter.Inc()
		return errReplyUnavailable.send(c)
	}
	contracts, err := viewContracts(*job)
	if err != nil {
		slog.Error("decoding legal cancellation contracts failed", "job_id", job.ID)
		errorsCounter.Inc()
		return errReplyUnavailable.send(c)
	}
	return c.JSON(confirmationView{
		Reference:  action.Reference,
		ReceivedAt: action.ReceivedAt.UTC(),
		Language:   action.Language,
		Status:     job.Status,
		Contracts:  contracts,
	})
}

func (h *cancellationConfirmationHandler) confirm(c *fiber.Ctx) error {
	request, job, hash, reply := h.findJob(c)
	if reply != nil {
		return reply.send(c)
	}
	if job.Status != jobAwaitingConfirmation {
		return errReplyAlreadyDecided.send(c)
	}
	selected, ok := validSelection(*job, request.ContractIDs)
	if !ok {
		return errReplyInvalidSelected.send(c)
	}
	encoded, _ := json.Marshal(selected)
	if reply := h.decide(job, hash, jobConfirmed, string(encoded)); reply != nil {
		return reply.send(c)
	}
	return c.Status(http.StatusAccepted).JSON(fiber.Map{"status": jobConfirmed})
}

func (h *cancellationConfirmationHandler) reject(c *fiber.Ctx) error {
	_, job, hash, reply := h.findJob(c)
	if reply != nil {
		return reply.send(c)
	}
	if job.Status != jobAwaitingConfirmation {
		return errReplyAlreadyDecided.send(c)
	}
	if reply := h.decide(job, hash, jobRejected, ""); reply != nil {
		return reply.send(c)
	}
	return c.JSON(fiber.Map{"status": jobRejected})
}

// decide stores the decision and wakes the worker.
func (h *cancellationConfirmationHandler) decide(job *LegalCancellationJob, hash, status, selected string) *apiError {
	decided, err := h.store.DecideLegalCancellation(hash, status, selected, h.now())
	if err != nil {
		slog.Error("storing a cancellation decision failed", "job_id", job.ID)
		errorsCounter.Inc()
		return errReplyUnavailable
	}
	if !decided {
		return h.notDecidedReply(hash)
	}
	legalCancellationOutcomes.WithLabelValues(status).Inc()
	slog.Info("legal cancellation decided by the address owner", "job_id", job.ID, "status", status)
	if h.wake != nil {
		h.wake()
	}
	return nil
}

// notDecidedReply tells a decision made before (409) from a token that
// expired since it was looked up (404, like any expired token).
func (h *cancellationConfirmationHandler) notDecidedReply(hash string) *apiError {
	job, err := h.store.FindLegalCancellationByToken(hash, h.now())
	if err != nil {
		errorsCounter.Inc()
		return errReplyUnavailable
	}
	if job == nil {
		return errReplyNotFound
	}
	return errReplyAlreadyDecided
}

// validSelection requires at least one id, every one a selectable contract
// of the job; repeated ids count once.
func validSelection(job LegalCancellationJob, ids []string) ([]string, bool) {
	if len(ids) == 0 || len(ids) > maxSelectedContracts {
		return nil, false
	}
	contracts, err := decodeContracts(job.Contracts)
	if err != nil {
		return nil, false
	}
	var selected []string
	for _, id := range ids {
		if !selectableID(contracts, id) {
			return nil, false
		}
		if !containsString(selected, id) {
			selected = append(selected, id)
		}
	}
	return selected, true
}

func selectableID(contracts []Contract, id string) bool {
	for _, contract := range contracts {
		if contract.ID == id {
			return selectableAtLookup(contract)
		}
	}
	return false
}

// viewContracts shows the latest known state: the result (or progress) once
// processing started, else the contracts found.
func viewContracts(job LegalCancellationJob) ([]contractViewItem, error) {
	contracts, err := decodeContracts(job.Contracts)
	if err != nil {
		return nil, err
	}
	switch {
	case job.Result != "":
		result, err := decodeResult(job.Result)
		if err != nil {
			return nil, err
		}
		contracts = result.Contracts
	case job.Selected != "":
		if contracts, err = markUnselected(contracts, job.Selected); err != nil {
			return nil, err
		}
	}
	items := make([]contractViewItem, 0, len(contracts))
	for _, contract := range contracts {
		items = append(items, contractView(contract, job.Status == jobAwaitingConfirmation))
	}
	return items, nil
}

func contractView(contract Contract, deciding bool) contractViewItem {
	item := contractViewItem{
		ID:          contract.ID,
		Service:     contract.Service,
		Provider:    providerSlug(contract.Provider),
		State:       contract.State,
		EndsAt:      utcPointer(contract.EndsAt),
		Selectable:  deciding && selectableAtLookup(contract),
		NotSelected: contract.Reason == reasonNotSelected,
	}
	if contract.Product != "" {
		product := contract.Product
		item.Product = &product
	}
	if contract.EndsAt == nil {
		item.RenewsAt = utcPointer(contract.RenewsAt)
	}
	return item
}

// providerSlug is Payments' provider slug; rows from before providers were
// recorded are Lemon Squeezy.
func providerSlug(slug string) string {
	slug = strings.ToLower(strings.TrimSpace(slug))
	if slug == "" {
		return "lemonsqueezy"
	}
	return slug
}

func utcPointer(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	utc := t.UTC()
	return &utc
}
