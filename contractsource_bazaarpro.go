package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/Flou21/feedback/clients/bazaarpro"
)

// Account kinds of the BazaarPro internal API. Both are reached through a
// BazaarPro login email, which BazaarPro does not verify at signup.
const (
	accountBazaarProLogin  = "bazaarpro_login"          // the login email as Payments user id
	accountBazaarProLinked = "bazaarpro_linked_coflnet" // the Coflnet account linked to the BazaarPro user
)

// errBazaarProResponse is a 200 that does not follow the contract (missing
// list, unknown kind, empty id); retried like any upstream error.
var errBazaarProResponse = errors.New("unexpected BazaarPro internal API response")

// foundViaBazaarProLogin reports whether the account was reached through a
// BazaarPro login email rather than an address the account itself holds.
func foundViaBazaarProLogin(kind string) bool {
	return kind == accountBazaarProEmail || kind == accountBazaarProLogin || kind == accountBazaarProLinked
}

// unauthorizedLogInterval keeps retries from repeating the 401 log.
const unauthorizedLogInterval = 10 * time.Minute

// bazaarProAccountResolver asks BazaarPro-API's internal
// POST /internal/v1/payment-accounts for the Payments user ids of the BazaarPro
// user with the submitted login email: the email account and, when linked,
// the Coflnet account. An empty list is the only "no account" answer, every
// other failure is retried.
//
// The email-as-id accounts are asked as well: deleting a BazaarPro user
// removes it without cancelling its Payments subscriptions, so the endpoint
// returns nothing while such a subscription still renews.
type bazaarProAccountResolver struct {
	client *bazaarpro.ClientWithResponses
	now    func() time.Time

	mu                   sync.Mutex
	unauthorizedLoggedAt time.Time
}

func newBazaarProAccountResolver(baseURL, token string, httpClient *http.Client) (*bazaarProAccountResolver, error) {
	options := []bazaarpro.ClientOption{bazaarpro.WithHTTPClient(httpClient)}
	if token != "" {
		options = append(options, bazaarpro.WithRequestEditorFn(bearerToken(token)))
	}
	client, err := bazaarpro.NewClientWithResponses(baseURL, options...)
	if err != nil {
		return nil, err
	}
	return &bazaarProAccountResolver{client: client, now: time.Now}, nil
}

func (r *bazaarProAccountResolver) Coverage() lookupCoverage {
	return lookupCoverage{Searched: []string{
		"BazaarPro accounts via the BazaarPro internal API (login email account, and BazaarPro plans on the linked Coflnet account)",
		"BazaarPro email account (login email as Payments user id, for deleted BazaarPro users)",
	}}
}

func bearerToken(token string) bazaarpro.RequestEditorFn {
	return func(_ context.Context, request *http.Request) error {
		request.Header.Set("Authorization", "Bearer "+token)
		return nil
	}
}

// ResolveAccounts returns the endpoint's accounts first, so they win the
// dedupe over the same id guessed from the email. An endpoint failure fails
// the whole lookup; there is no silent fallback to the guess alone.
func (r *bazaarProAccountResolver) ResolveAccounts(ctx context.Context, email string) ([]paymentsAccount, error) {
	accounts, err := r.endpointAccounts(ctx, email)
	if err != nil {
		return nil, err
	}
	guessed, _ := bazaarProEmailResolver{}.ResolveAccounts(ctx, email)
	return append(accounts, guessed...), nil
}

func (r *bazaarProAccountResolver) endpointAccounts(ctx context.Context, email string) ([]paymentsAccount, error) {
	response, err := r.client.GetPaymentAccountsWithResponse(ctx, bazaarpro.GetPaymentAccountsJSONRequestBody{Email: email})
	if err != nil {
		return nil, err
	}
	status := response.StatusCode()
	if status == http.StatusUnauthorized {
		r.logUnauthorized()
	}
	if status != http.StatusOK || response.JSON200 == nil {
		return nil, &upstreamStatusError{service: "bazaarpro", status: status}
	}
	return bazaarProAccounts(response.JSON200.Accounts)
}

// logUnauthorized reports the misconfiguration at most once per interval.
func (r *bazaarProAccountResolver) logUnauthorized() {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if !r.unauthorizedLoggedAt.IsZero() && now.Sub(r.unauthorizedLoggedAt) < unauthorizedLogInterval {
		return
	}
	r.unauthorizedLoggedAt = now
	slog.Error("BazaarPro internal API refused the credentials; check BAZAARPRO_INTERNAL_TOKEN on both services")
}

// bazaarProAccounts maps the answer; a missing list (null) is not a clean
// empty answer.
func bazaarProAccounts(listed []bazaarpro.PaymentAccount) ([]paymentsAccount, error) {
	if listed == nil {
		return nil, errBazaarProResponse
	}
	accounts := make([]paymentsAccount, 0, len(listed))
	for _, account := range listed {
		mapped, err := bazaarProAccount(account)
		if err != nil {
			return nil, err
		}
		accounts = append(accounts, mapped)
	}
	return accounts, nil
}

// bazaarProAccount labels the email account BazaarPro. Of the linked Coflnet
// account only BazaarPro plans count: the login email is unverified, so it
// must not reach the account's SkyCofl contracts; those are found only through
// the account's own email (SkyIndexer), whose full listing wins the dedupe.
func bazaarProAccount(account bazaarpro.PaymentAccount) (paymentsAccount, error) {
	if account.PaymentUserId == "" {
		return paymentsAccount{}, errBazaarProResponse
	}
	switch account.Kind {
	case bazaarpro.Email:
		return paymentsAccount{userID: account.PaymentUserId, kind: accountBazaarProLogin, service: bazaarProService}, nil
	case bazaarpro.Coflnet:
		return paymentsAccount{userID: account.PaymentUserId, kind: accountBazaarProLinked, service: bazaarProService, only: isBazaarProPlan}, nil
	}
	return paymentsAccount{}, errBazaarProResponse
}
