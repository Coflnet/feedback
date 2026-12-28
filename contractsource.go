package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Contract is a subscription found for the submitter's email address. Source
// and Account are internal (Payments user ids, emails) and never leave the
// service; the API exposes only ID, Service, Product, Provider, State and dates.
type Contract struct {
	// ID is opaque and stable per job ("c1", "c2", ...), assigned after lookup.
	ID      string `json:"id,omitempty"`
	Source  string `json:"source"`
	Account string `json:"account"`
	// AccountKind tells staff how the account was found (accountCoflnet,
	// accountBazaarProEmail, accountBazaarProLogin, accountBazaarProLinked).
	AccountKind string     `json:"accountKind,omitempty"`
	Service     string     `json:"service"`
	ExternalID  string     `json:"externalId"`
	Provider    string     `json:"provider"`
	Product     string     `json:"product,omitempty"`
	PlanID      string     `json:"planId,omitempty"`
	Status      string     `json:"status"`
	RenewsAt    *time.Time `json:"renewsAt,omitempty"`
	EndsAt      *time.Time `json:"endsAt,omitempty"`
	CanResume   bool       `json:"canResume"`
	Country     string     `json:"country,omitempty"`
	Region      string     `json:"region,omitempty"`
	// State and Reason describe the contract for mails and the API; see the
	// contractState* constants.
	State  string `json:"state,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Processed marks a contract whose cancellation was decided.
	Processed bool `json:"processed,omitempty"`
}

// ContractSource finds and cancels the subscriptions an email address has
// with one payment backend. Implementations must treat "no account" as an
// empty result and every other failure as an error, so a broken upstream can
// never produce a "no contract found" mail.
type ContractSource interface {
	Name() string
	FindContracts(ctx context.Context, email string) ([]Contract, error)
	// Refresh returns the current state of a contract found earlier; false
	// means the source no longer lists it.
	Refresh(ctx context.Context, contract Contract) (Contract, bool, error)
	// Cancel cancels the contract at the end of its current period.
	Cancel(ctx context.Context, contract Contract) error
	// PaymentIDs lists the provider's ids of the contract's payments.
	PaymentIDs(ctx context.Context, contract Contract) ([]string, error)
}

var errUnknownSource = errors.New("contract source is not configured")

// lookupCoverage says, for the staff "not found" mail, what a lookup asked and
// which known places it cannot reach.
type lookupCoverage struct {
	Searched    []string
	NotSearched []string
}

func (c lookupCoverage) add(other lookupCoverage) lookupCoverage {
	c.Searched = append(c.Searched, other.Searched...)
	c.NotSearched = append(c.NotSearched, other.NotSearched...)
	return c
}

// coverageReporter is implemented by sources and resolvers that can describe
// what they search.
type coverageReporter interface {
	Coverage() lookupCoverage
}

// coverageOf combines the coverage of every part that reports one.
func coverageOf[T any](parts []T) lookupCoverage {
	var coverage lookupCoverage
	for _, part := range parts {
		if reporter, ok := any(part).(coverageReporter); ok {
			coverage = coverage.add(reporter.Coverage())
		}
	}
	return coverage
}

func (sources ContractSources) Coverage() lookupCoverage {
	return coverageOf(sources)
}

// ContractSources is the registry of configured sources.
type ContractSources []ContractSource

// FindContracts asks every source; any failure fails the whole lookup.
func (sources ContractSources) FindContracts(ctx context.Context, email string) ([]Contract, error) {
	var all []Contract
	for _, source := range sources {
		contracts, err := source.FindContracts(ctx, email)
		if err != nil {
			return nil, err
		}
		all = append(all, contracts...)
	}
	return all, nil
}

func (sources ContractSources) source(name string) (ContractSource, error) {
	for _, source := range sources {
		if source.Name() == name {
			return source, nil
		}
	}
	return nil, errUnknownSource
}

func (sources ContractSources) Refresh(ctx context.Context, contract Contract) (Contract, bool, error) {
	source, err := sources.source(contract.Source)
	if err != nil {
		return contract, false, err
	}
	return source.Refresh(ctx, contract)
}

func (sources ContractSources) Cancel(ctx context.Context, contract Contract) error {
	source, err := sources.source(contract.Source)
	if err != nil {
		return err
	}
	return source.Cancel(ctx, contract)
}

func (sources ContractSources) PaymentIDs(ctx context.Context, contract Contract) ([]string, error) {
	source, err := sources.source(contract.Source)
	if err != nil {
		return nil, err
	}
	return source.PaymentIDs(ctx, contract)
}

// ContractSourcesFromEnv builds the configured sources. Automatic
// cancellation processing runs only when every source of the list is
// configured: a missing one would turn its customers into "not found" mails.
//
// Today: sky-payments (PAYMENTS_BASE_URL) with the Coflnet account (resolved
// through SkyIndexer, SKY_INDEXER_BASE_URL) and the BazaarPro accounts (see
// bazaarProResolverFromEnv). Another Payments instance is one more entry here
// with its own resolvers; a non-Payments backend is one more ContractSource
// implementation.
func ContractSourcesFromEnv() (ContractSources, bool, error) {
	paymentsURL := strings.TrimSpace(os.Getenv("PAYMENTS_BASE_URL"))
	indexerURL := strings.TrimSpace(os.Getenv("SKY_INDEXER_BASE_URL"))
	if !validBaseURL(paymentsURL) || !validBaseURL(indexerURL) {
		return nil, false, nil
	}
	httpClient := newUpstreamHTTPClient()
	coflnet, err := newCoflnetAccountResolver(indexerURL, httpClient)
	if err != nil {
		return nil, false, err
	}
	bazaarPro, err := bazaarProResolverFromEnv(httpClient)
	if err != nil {
		return nil, false, err
	}
	skyPayments, err := newPaymentsContractSource("sky-payments", paymentsURL, httpClient, coflnet, bazaarPro)
	if err != nil {
		return nil, false, err
	}
	return ContractSources{skyPayments}, true, nil
}

var errInvalidBazaarProURL = errors.New("BAZAARPRO_INTERNAL_URL is not an http(s) URL")

// bazaarProResolverFromEnv uses BazaarPro-API's internal endpoint
// (BAZAARPRO_INTERNAL_URL, optional BAZAARPRO_INTERNAL_TOKEN) when configured.
// Without it, the login email is guessed as Payments user id, which misses
// BazaarPro subscriptions paid through a linked Coflnet account with another
// email. A set but invalid URL is an error, never a silent fallback.
func bazaarProResolverFromEnv(httpClient *http.Client) (accountResolver, error) {
	baseURL := strings.TrimSpace(os.Getenv("BAZAARPRO_INTERNAL_URL"))
	if baseURL == "" {
		return bazaarProEmailResolver{}, nil
	}
	if !validBaseURL(baseURL) {
		return nil, errInvalidBazaarProURL
	}
	return newBazaarProAccountResolver(baseURL, strings.TrimSpace(os.Getenv("BAZAARPRO_INTERNAL_TOKEN")), httpClient)
}

func validBaseURL(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}
