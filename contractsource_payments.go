package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/Flou21/feedback/clients/indexer"
	"github.com/Flou21/feedback/clients/payments"
)

const (
	serviceSkyCofl   = "SkyCofl"
	serviceBazaarPro = "BazaarPro"
	// bazaarProPlanPrefix is BazaarPro's monthly plan slug; every BazaarPro
	// plan slug starts with it (BazaarPro-API accounts.ts isBazaarProProduct).
	bazaarProPlanPrefix = "l_bazaarpro"
)

// paymentsAccount is a Payments user id the submitted email maps to, with the
// service its subscriptions belong to.
type paymentsAccount struct {
	userID  string
	kind    string
	service func(productSlug string) string
	// only, when set, keeps only the subscriptions whose product slug it accepts.
	only func(productSlug string) bool
}

// Account kinds, shown in the staff mails.
const (
	accountCoflnet        = "coflnet"
	accountBazaarProEmail = "bazaarpro_email" // BazaarPro login email, unverified at signup
)

// accountResolver maps an email address to Payments accounts. A resolver
// returns no accounts when the address has none.
type accountResolver interface {
	ResolveAccounts(ctx context.Context, email string) ([]paymentsAccount, error)
}

// paymentsContractSource lists and cancels subscriptions of one Payments
// instance through the generated client (clients/payments). It only calls
// GET /api/Subscription/u/{userId}, GET /api/Subscription/{id}/invoices and
// DELETE /api/Subscription/cancel/{id}.
type paymentsContractSource struct {
	name      string
	client    *payments.ClientWithResponses
	resolvers []accountResolver
}

func newPaymentsContractSource(name, baseURL string, httpClient *http.Client, resolvers ...accountResolver) (*paymentsContractSource, error) {
	client, err := payments.NewClientWithResponses(baseURL, payments.WithHTTPClient(httpClient))
	if err != nil {
		return nil, err
	}
	return &paymentsContractSource{name: name, client: client, resolvers: resolvers}, nil
}

func (s *paymentsContractSource) Name() string { return s.name }

func (s *paymentsContractSource) Coverage() lookupCoverage {
	return coverageOf(s.resolvers)
}

// FindContracts merges the subscriptions of every resolved account and drops
// repeated external ids, keeping the first account's.
func (s *paymentsContractSource) FindContracts(ctx context.Context, email string) ([]Contract, error) {
	accounts, err := s.accounts(ctx, email)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var contracts []Contract
	for _, account := range accounts {
		listed, err := s.list(ctx, account)
		if err != nil {
			return nil, err
		}
		for _, contract := range listed {
			if contract.ExternalID != "" && seen[contract.ExternalID] {
				continue
			}
			seen[contract.ExternalID] = true
			contracts = append(contracts, contract)
		}
	}
	return contracts, nil
}

// accounts asks every resolver and drops repeated user ids.
func (s *paymentsContractSource) accounts(ctx context.Context, email string) ([]paymentsAccount, error) {
	seen := map[string]bool{}
	var accounts []paymentsAccount
	for _, resolver := range s.resolvers {
		resolved, err := resolver.ResolveAccounts(ctx, email)
		if err != nil {
			return nil, err
		}
		for _, account := range resolved {
			if !seen[account.userID] {
				seen[account.userID] = true
				accounts = append(accounts, account)
			}
		}
	}
	return accounts, nil
}

func (s *paymentsContractSource) list(ctx context.Context, account paymentsAccount) ([]Contract, error) {
	response, err := s.client.GetUserSubscriptionsWithResponse(ctx, account.userID)
	if err != nil {
		return nil, err
	}
	if response.StatusCode() != http.StatusOK || response.JSON200 == nil {
		return nil, &upstreamStatusError{service: "payments", status: response.StatusCode()}
	}
	contracts := make([]Contract, 0, len(*response.JSON200))
	for _, subscription := range *response.JSON200 {
		if account.only != nil && !account.only(productSlug(subscription)) {
			continue
		}
		contracts = append(contracts, s.toContract(account, subscription))
	}
	return contracts, nil
}

func productSlug(subscription payments.UserSubscription) string {
	if subscription.Product == nil {
		return ""
	}
	return valueOf(subscription.Product.Slug)
}

func (s *paymentsContractSource) toContract(account paymentsAccount, subscription payments.UserSubscription) Contract {
	contract := Contract{
		Source:      s.name,
		Account:     account.userID,
		AccountKind: account.kind,
		ExternalID:  valueOf(subscription.ExternalId),
		Provider:    valueOf(subscription.ProviderSlug),
		PlanID:      valueOf(subscription.ProviderPlanId),
		Status:      valueOf(subscription.Status),
		RenewsAt:    knownTime(subscription.RenewsAt),
		EndsAt:      knownTime(subscription.EndsAt),
		CanResume:   subscription.CanResume != nil && *subscription.CanResume,
		Country:     valueOf(subscription.CheckoutCountry),
		Region:      valueOf(subscription.CheckoutRegion),
	}
	if subscription.Product != nil {
		contract.Product = valueOf(subscription.Product.Title)
	}
	contract.Service = account.service(productSlug(subscription))
	return contract
}

// knownTime drops the zero DateTime .NET serialises for unset values.
func knownTime(value *time.Time) *time.Time {
	if value == nil || value.Year() < 2000 {
		return nil
	}
	return value
}

// Refresh re-lists the contract's account and returns its current state.
func (s *paymentsContractSource) Refresh(ctx context.Context, contract Contract) (Contract, bool, error) {
	account := paymentsAccount{userID: contract.Account, kind: contract.AccountKind, service: func(string) string { return contract.Service }}
	listed, err := s.list(ctx, account)
	if err != nil {
		return contract, false, err
	}
	for _, current := range listed {
		if current.ExternalID == contract.ExternalID {
			return current, true, nil
		}
	}
	return contract, false, nil
}

// Cancel cancels at period end via
// DELETE /api/Subscription/cancel/{externalId}?userId=. Payments maps its
// ApiException (not owned, provider refused, Google Play managed) to 400,
// including SubscriptionBusyException, which only means another request holds
// the subscription's change lease and is retried.
func (s *paymentsContractSource) Cancel(ctx context.Context, contract Contract) error {
	userID := contract.Account
	params := &payments.CancelSubscriptionParams{UserId: &userID}
	response, err := s.client.CancelSubscriptionWithResponse(ctx, contract.ExternalID, params)
	if err != nil {
		return err
	}
	status := response.StatusCode()
	if status >= 200 && status < 300 {
		return nil
	}
	statusErr := &upstreamStatusError{service: "payments", status: status}
	if status != http.StatusBadRequest {
		return statusErr
	}
	if paymentsBusy(response.Body) {
		return errors.Join(errSubscriptionBusy, statusErr)
	}
	return errors.Join(errCancelRejected, statusErr)
}

// PaymentIDs lists the contract's invoice ids via
// GET /api/Subscription/{externalId}/invoices?userId=; Payments answers 400
// for a subscription the account does not own.
func (s *paymentsContractSource) PaymentIDs(ctx context.Context, contract Contract) ([]string, error) {
	userID := contract.Account
	params := &payments.GetSubscriptionInvoicesParams{UserId: &userID}
	response, err := s.client.GetSubscriptionInvoicesWithResponse(ctx, contract.ExternalID, params)
	if err != nil {
		return nil, err
	}
	if response.StatusCode() != http.StatusOK || response.JSON200 == nil {
		return nil, &upstreamStatusError{service: "payments", status: response.StatusCode()}
	}
	ids := make([]string, 0, len(*response.JSON200))
	for _, invoice := range *response.JSON200 {
		if id := valueOf(invoice.Id); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// paymentsBusyMessage is the fixed text of Payments' SubscriptionBusyException
// ("A subscription change is already being processed. Please retry shortly.").
// It has no slug and shares HTTP 400 with permanent errors, so only its message
// tells them apart; a dedicated slug or a 409 in Payments would be sturdier.
const paymentsBusyMessage = "already being processed"

// paymentsBusy reads Payments' {"Message": ..., "Slug": ...} error body.
func paymentsBusy(body []byte) bool {
	var apiError struct {
		Message string
		Slug    string
	}
	if err := json.Unmarshal(body, &apiError); err != nil {
		return bytes.Contains(bytes.ToLower(body), []byte(paymentsBusyMessage))
	}
	return strings.Contains(strings.ToLower(apiError.Message), paymentsBusyMessage)
}

// coflnetAccountResolver finds the Coflnet account (SkyCofl, and BazaarPro
// checkouts of users with a linked Google login) through SkyIndexer's
// GET /User/{email}; its Payments user id is the numeric account id.
type coflnetAccountResolver struct {
	client *indexer.ClientWithResponses
}

func newCoflnetAccountResolver(baseURL string, httpClient *http.Client) (*coflnetAccountResolver, error) {
	client, err := indexer.NewClientWithResponses(baseURL, indexer.WithHTTPClient(httpClient))
	if err != nil {
		return nil, err
	}
	return &coflnetAccountResolver{client: client}, nil
}

// ResolveAccounts accepts the indexer's answer only for the exact submitted
// address: GET /User/{email} also matches numeric and Google ids, so a
// crafted value must never resolve to someone else's account.
func (r *coflnetAccountResolver) ResolveAccounts(ctx context.Context, email string) ([]paymentsAccount, error) {
	user, err := r.lookupUser(ctx, email)
	if errors.Is(err, errUserNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(strings.TrimSpace(user.email), strings.TrimSpace(email)) {
		slog.Warn("indexer returned an account with a different email; ignoring it")
		return nil, nil
	}
	return []paymentsAccount{{userID: strconv.Itoa(user.id), kind: accountCoflnet, service: coflnetService}}, nil
}

func (r *coflnetAccountResolver) Coverage() lookupCoverage {
	return lookupCoverage{Searched: []string{"Coflnet account via SkyIndexer"}}
}

// coflnetService labels BazaarPro plans on the Coflnet account; everything
// else there is SkyCofl.
func coflnetService(productSlug string) string {
	if isBazaarProPlan(productSlug) {
		return serviceBazaarPro
	}
	return serviceSkyCofl
}

// isBazaarProPlan mirrors BazaarPro-API accounts.ts isBazaarProProduct.
func isBazaarProPlan(productSlug string) bool {
	return strings.HasPrefix(productSlug, bazaarProPlanPrefix)
}

type indexedUser struct {
	id    int
	email string
}

// lookupUser resolves the address; the generated client path-escapes it.
// SkyIndexer has no error handler for CoflnetException("user_not_found"), so
// a missing user surfaces as a 500 from the developer exception page whose
// body contains the exception text ("User not found (, user_not_found)").
// Only that marker means "not found"; every other failure, including a bare
// 404 from a wrong base URL, is transient so a misconfiguration can never
// mass-send "no contract" mails.
func (r *coflnetAccountResolver) lookupUser(ctx context.Context, email string) (indexedUser, error) {
	response, err := r.client.GetUserWithResponse(ctx, email)
	if err != nil {
		return indexedUser{}, err
	}
	if response.StatusCode() == http.StatusOK && response.JSON200 != nil && response.JSON200.Id != nil {
		return indexedUser{id: int(*response.JSON200.Id), email: valueOf(response.JSON200.Email)}, nil
	}
	if indexerUserNotFound(response.StatusCode(), response.Body) {
		return indexedUser{}, errUserNotFound
	}
	return indexedUser{}, &upstreamStatusError{service: "indexer", status: response.StatusCode()}
}

func indexerUserNotFound(status int, body []byte) bool {
	if status < 400 {
		return false
	}
	return bytes.Contains(body, []byte("user_not_found")) || bytes.Contains(body, []byte("User not found"))
}

// bazaarProEmailResolver returns BazaarPro's email account: BazaarPro books
// subscriptions on the raw login email as Payments user id (MD5 hex when
// longer than 32 characters, BazaarPro-API PaymentServiceClient.ts
// normalizeUserId). Every subscription there belongs to BazaarPro.
//
// BazaarPro stores the email as typed at signup (or as Google/Discord report
// it) without lowercasing, and logins match it exactly. So the submitted
// spelling is asked first, then its lowercase form, which Google logins and
// people who typed it in lowercase have; other spellings cannot be guessed.
type bazaarProEmailResolver struct{}

func (bazaarProEmailResolver) ResolveAccounts(_ context.Context, email string) ([]paymentsAccount, error) {
	variants := []string{email}
	if lower := strings.ToLower(email); lower != email {
		variants = append(variants, lower)
	}
	accounts := make([]paymentsAccount, 0, len(variants))
	for _, variant := range variants {
		accounts = append(accounts, paymentsAccount{userID: bazaarProPaymentsUserID(variant), kind: accountBazaarProEmail, service: bazaarProService})
	}
	return accounts, nil
}

func (bazaarProEmailResolver) Coverage() lookupCoverage {
	return lookupCoverage{
		Searched: []string{"BazaarPro email account (login email as Payments user id; BAZAARPRO_INTERNAL_URL is not configured)"},
		NotSearched: []string{"BazaarPro subscriptions booked on a linked Coflnet account whose email differs from the BazaarPro login email " +
			"(configure BAZAARPRO_INTERNAL_URL to search them)"},
	}
}

func bazaarProService(string) string { return serviceBazaarPro }

// bazaarProPaymentsUserID mirrors normalizeUserId: JavaScript's length counts
// UTF-16 code units, and the hash is over the UTF-8 bytes.
func bazaarProPaymentsUserID(email string) string {
	if len(utf16.Encode([]rune(email))) <= 32 {
		return email
	}
	sum := md5.Sum([]byte(email))
	return hex.EncodeToString(sum[:])
}
