package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
)

// fakePayments answers GET /api/Subscription/u/{userId} from a map of user
// ids to JSON lists and records every request.
type fakePayments struct {
	mu          sync.Mutex
	lists       map[string]string
	requests    []string
	cancelCode  int
	cancelBody  string
	cancelQuery []string
}

func (p *fakePayments) handler(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, r.Method+" "+r.URL.EscapedPath())
	if r.Method == http.MethodDelete {
		p.cancelQuery = append(p.cancelQuery, r.URL.Query().Get("userId"))
		jsonHandler(p.cancelCode, p.cancelBody)(w, r)
		return
	}
	userID := strings.TrimPrefix(r.URL.Path, "/api/Subscription/u/")
	body, ok := p.lists[userID]
	if !ok {
		body = "[]"
	}
	jsonHandler(http.StatusOK, body)(w, r)
}

type sourceHarness struct {
	payments *fakePayments
	indexer  *httptest.Server
	source   *paymentsContractSource
}

func newSourceHarness(t *testing.T, indexer http.HandlerFunc) *sourceHarness {
	t.Helper()
	h := &sourceHarness{payments: &fakePayments{lists: map[string]string{}, cancelCode: http.StatusOK}}
	paymentsServer := httptest.NewServer(http.HandlerFunc(h.payments.handler))
	h.indexer = httptest.NewServer(indexer)
	t.Cleanup(paymentsServer.Close)
	t.Cleanup(h.indexer.Close)
	t.Setenv("PAYMENTS_BASE_URL", paymentsServer.URL)
	t.Setenv("SKY_INDEXER_BASE_URL", h.indexer.URL)
	if _, set := os.LookupEnv("BAZAARPRO_INTERNAL_URL"); !set {
		t.Setenv("BAZAARPRO_INTERNAL_URL", "")
	}
	sources, ok, err := ContractSourcesFromEnv()
	if err != nil || !ok || len(sources) != 1 {
		t.Fatalf("sources=%v ok=%v err=%v", sources, ok, err)
	}
	h.source = sources[0].(*paymentsContractSource)
	return h
}

func unusedHandler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusTeapot)
	}
}

func jsonHandler(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func indexerUser(id, email string) http.HandlerFunc {
	return jsonHandler(http.StatusOK, `{"id":`+id+`,"email":"`+email+`","googleId":"x"}`)
}

func indexerNotFound() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("User not found (, user_not_found)"))
	}
}

func TestCoflnetResolverPathEscapesEmail(t *testing.T) {
	const email = "a/b?c#d%e+f@example.com"
	var escapedPath, decodedPath, rawQuery string
	h := newSourceHarness(t, func(w http.ResponseWriter, r *http.Request) {
		escapedPath, decodedPath, rawQuery = r.URL.EscapedPath(), r.URL.Path, r.URL.RawQuery
		indexerUser("42", "a/b?c#d%e+f@example.com")(w, r)
	})

	accounts, err := h.source.resolvers[0].ResolveAccounts(context.Background(), email)

	if err != nil || len(accounts) != 1 || accounts[0].userID != "42" {
		t.Fatalf("accounts=%#v err=%v", accounts, err)
	}
	if escapedPath != "/User/a%2Fb%3Fc%23d%25e+f@example.com" || decodedPath != "/User/"+email || rawQuery != "" {
		t.Fatalf("email was not path-escaped: escaped=%q decoded=%q query=%q", escapedPath, decodedPath, rawQuery)
	}
}

func TestCoflnetResolverMapsIndexerErrors(t *testing.T) {
	tests := []struct {
		name     string
		handler  http.HandlerFunc
		notFound bool
	}{
		{"developer exception page", indexerNotFound(), true},
		{"problem details", jsonHandler(http.StatusInternalServerError, `{"title":"user_not_found"}`), true},
		{"bare 404 from a wrong base URL", jsonHandler(http.StatusNotFound, ``), false},
		{"other 500", jsonHandler(http.StatusInternalServerError, `{"title":"database down"}`), false},
		{"200 without id", jsonHandler(http.StatusOK, `{"email":"jane@example.com"}`), false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newSourceHarness(t, test.handler)
			accounts, err := h.source.resolvers[0].ResolveAccounts(context.Background(), testCustomer)
			if test.notFound && (err != nil || len(accounts) != 0) {
				t.Fatalf("expected no account, got %v %v", accounts, err)
			}
			if !test.notFound && err == nil {
				t.Fatal("expected a transient error")
			}
			if err != nil && strings.Contains(err.Error(), testCustomer) {
				t.Fatalf("error text contains the email: %v", err)
			}
		})
	}
}

func TestCoflnetResolverIgnoresAccountWithOtherEmail(t *testing.T) {
	h := newSourceHarness(t, indexerUser("42", "someone-else@example.com"))
	accounts, err := h.source.resolvers[0].ResolveAccounts(context.Background(), "12345")
	if err != nil || len(accounts) != 0 {
		t.Fatalf("an id lookup must not resolve to another account: %v %v", accounts, err)
	}
	accounts, _ = newSourceHarness(t, indexerUser("42", "JANE@example.com")).source.resolvers[0].ResolveAccounts(context.Background(), testCustomer)
	if len(accounts) != 1 {
		t.Fatal("email comparison must ignore case")
	}
}

func TestBazaarProPaymentsUserIDMatchesNormalizeUserID(t *testing.T) {
	// Expected values computed with BazaarPro-API's normalizeUserId in Node.
	tests := map[string]string{
		"jane@example.com":                          "jane@example.com",
		"averyveryverylongemailaddress@example.com": "ad1f570137fab37b02ae2630cf842d0e",
		"Averyveryverylongemailaddress@Example.com": "e709ab837a507ad04a5de8afed506e7e",
		// 31 UTF-16 units but 51 bytes: JavaScript keeps it.
		"üüüüüüüüüüüüüüüüüüüü@example.de": "üüüüüüüüüüüüüüüüüüüü@example.de",
		// 22 runes but 33 UTF-16 units (surrogate pairs): JavaScript hashes it.
		"😀😀😀😀😀😀😀😀😀😀😀@example.de": "9deafa143587f2ffbbdf7648e856bfc1",
	}
	for email, want := range tests {
		if got := bazaarProPaymentsUserID(email); got != want {
			t.Errorf("%q: got %q, want %q", email, got, want)
		}
	}
}

func TestBazaarProResolverAsksSubmittedAndLowercaseSpelling(t *testing.T) {
	accounts, _ := bazaarProEmailResolver{}.ResolveAccounts(context.Background(), "Jane.Doe@Example.com")
	if len(accounts) != 2 || accounts[0].userID != "Jane.Doe@Example.com" || accounts[1].userID != "jane.doe@example.com" {
		t.Fatalf("accounts = %#v", accounts)
	}
	accounts, _ = bazaarProEmailResolver{}.ResolveAccounts(context.Background(), "averyveryverylongemailaddress@example.com")
	if len(accounts) != 1 || accounts[0].userID != "ad1f570137fab37b02ae2630cf842d0e" {
		t.Fatalf("a lowercase address is asked once, hashed: %#v", accounts)
	}
	if accounts[0].service("anything") != serviceBazaarPro {
		t.Fatal("everything on the email account belongs to BazaarPro")
	}
}

func TestFindContractsMergesAccountsLabelsServicesAndDedupes(t *testing.T) {
	h := newSourceHarness(t, indexerUser("42", "Jane@Example.com"))
	h.payments.lists["42"] = `[
		{"externalId":"sub_1","providerSlug":"stripe","status":"active","renewsAt":"2027-01-09T17:30:00Z",
		 "checkoutCountry":"US","checkoutRegion":"NY","product":{"slug":"premium","title":"Premium"}},
		{"externalId":"sub_2","providerSlug":"paypal","status":"active","product":{"slug":"l_bazaarpro-year","title":"BazaarPro Year"}}]`
	h.payments.lists["Jane@Example.com"] = `[
		{"externalId":"sub_2","providerSlug":"paypal","status":"active","product":{"slug":"l_bazaarpro-year"}},
		{"externalId":"sub_3","providerSlug":"","status":"active","renewsAt":"0001-01-01T00:00:00Z","product":{"slug":"pro","title":"Pro"}}]`
	h.payments.lists["jane@example.com"] = `[{"externalId":"sub_4","providerSlug":"stripe","status":"active"}]`

	contracts, err := ContractSources{h.source}.FindContracts(context.Background(), "Jane@Example.com")

	if err != nil || len(contracts) != 4 {
		t.Fatalf("contracts=%#v err=%v", contracts, err)
	}
	want := []struct{ external, account, service string }{
		{"sub_1", "42", serviceSkyCofl},
		{"sub_2", "42", serviceBazaarPro},
		{"sub_3", "Jane@Example.com", serviceBazaarPro},
		{"sub_4", "jane@example.com", serviceBazaarPro},
	}
	for index, expected := range want {
		got := contracts[index]
		if got.ExternalID != expected.external || got.Account != expected.account || got.Service != expected.service || got.Source != "sky-payments" {
			t.Errorf("contract %d = %#v, want %#v", index, got, expected)
		}
	}
	first := contracts[0]
	if first.Country != "US" || first.Region != "NY" || first.RenewsAt == nil || first.Product != "Premium" {
		t.Fatalf("fields not mapped: %#v", first)
	}
	if contracts[2].RenewsAt != nil {
		t.Fatal(".NET's zero DateTime must be treated as unknown")
	}
}

func TestFindContractsFailsWhenAnyAccountFails(t *testing.T) {
	h := newSourceHarness(t, jsonHandler(http.StatusBadGateway, ""))
	if _, err := h.source.FindContracts(context.Background(), testCustomer); err == nil {
		t.Fatal("an indexer failure must fail the lookup, never report no contracts")
	}
}

func TestUpstreamResponseBodyIsCapped(t *testing.T) {
	h := newSourceHarness(t, indexerNotFound())
	h.payments.lists[testCustomer] = `[{"externalId":"` + strings.Repeat("x", upstreamResponseLimit) + `"}]`

	_, err := h.source.FindContracts(context.Background(), testCustomer)

	if !errors.Is(err, errResponseTooLarge) {
		t.Fatalf("expected errResponseTooLarge, got %v", err)
	}
	if kind := upstreamErrorKind(err); kind[1] != "response_too_large" {
		t.Fatalf("kind = %v", kind)
	}
}

func TestUpstreamResponseAtTheCapIsAccepted(t *testing.T) {
	h := newSourceHarness(t, indexerNotFound())
	prefix, suffix := `[{"externalId":"`, `"}]`
	h.payments.lists[testCustomer] = prefix + strings.Repeat("x", upstreamResponseLimit-len(prefix)-len(suffix)) + suffix

	contracts, err := h.source.FindContracts(context.Background(), testCustomer)

	if err != nil || len(contracts) != 1 {
		t.Fatalf("body of exactly the cap was rejected: %v", err)
	}
}

func TestPaymentsCancelSendsAccountAndMapsStatus(t *testing.T) {
	tests := []struct {
		status   int
		ok       bool
		rejected bool
	}{
		{http.StatusOK, true, false},
		{http.StatusNoContent, true, false},
		{http.StatusBadRequest, false, true},
		{http.StatusInternalServerError, false, false},
		{http.StatusNotFound, false, false},
	}
	for _, test := range tests {
		h := newSourceHarness(t, unusedHandler(t))
		h.payments.cancelCode, h.payments.cancelBody = test.status, `{"Message":"Subscription not found"}`

		err := ContractSources{h.source}.Cancel(context.Background(), Contract{Source: "sky-payments", Account: "Jane@Example.com", ExternalID: "I-AB/1"})

		if strings.Join(h.payments.requests, ",") != "DELETE /api/Subscription/cancel/I-AB%2F1" || h.payments.cancelQuery[0] != "Jane@Example.com" {
			t.Fatalf("requests %v userId=%v", h.payments.requests, h.payments.cancelQuery)
		}
		if (err == nil) != test.ok || errors.Is(err, errCancelRejected) != test.rejected {
			t.Fatalf("status %d: err=%v", test.status, err)
		}
	}
}

func TestPaymentsCancelTreatsBusyLockAsTransient(t *testing.T) {
	tests := []struct {
		name string
		body string
		busy bool
	}{
		// Payments' Startup error handler: JsonConvert.SerializeObject(new { ex.Message })
		{"busy", `{"Message":"A subscription change is already being processed. Please retry shortly."}`, true},
		{"busy camel case", `{"message":"A subscription change is already being processed. Please retry shortly."}`, true},
		{"busy plain text", `A subscription change is already being processed.`, true},
		{"not owned", `{"Message":"Subscription not found"}`, false},
		{"provider refused", `{"Message":"Stripe did not confirm the cancellation."}`, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newSourceHarness(t, unusedHandler(t))
			h.payments.cancelCode, h.payments.cancelBody = http.StatusBadRequest, test.body
			err := h.source.Cancel(context.Background(), Contract{Account: "42", ExternalID: "sub_1"})
			if errors.Is(err, errSubscriptionBusy) != test.busy || errors.Is(err, errCancelRejected) == test.busy {
				t.Fatalf("busy=%v rejected=%v, want busy=%v", errors.Is(err, errSubscriptionBusy), errors.Is(err, errCancelRejected), test.busy)
			}
		})
	}
}

func TestPaymentsRefreshReadsTheContractsAccount(t *testing.T) {
	h := newSourceHarness(t, unusedHandler(t))
	h.payments.lists["42"] = `[{"externalId":"sub_1","providerSlug":"stripe","status":"cancelled","endsAt":"2027-01-09T17:30:00Z"}]`
	contract := Contract{ID: "c1", Source: "sky-payments", Account: "42", Service: serviceSkyCofl, ExternalID: "sub_1", Status: "active"}

	current, found, err := ContractSources{h.source}.Refresh(context.Background(), contract)

	if err != nil || !found || current.Status != "cancelled" || current.EndsAt == nil || current.Service != serviceSkyCofl {
		t.Fatalf("current=%#v found=%v err=%v", current, found, err)
	}
	contract.ExternalID = "sub_gone"
	if _, found, err := h.source.Refresh(context.Background(), contract); found || err != nil {
		t.Fatalf("a missing subscription must be reported as not found: %v %v", found, err)
	}
}

func TestContractSourcesRefuseUnknownSource(t *testing.T) {
	err := ContractSources{}.Cancel(context.Background(), Contract{Source: "ane-payments"})
	if !errors.Is(err, errUnknownSource) {
		t.Fatalf("err = %v", err)
	}
}

func TestContractSourcesFromEnvRequiresBothURLs(t *testing.T) {
	t.Setenv("PAYMENTS_BASE_URL", "")
	t.Setenv("SKY_INDEXER_BASE_URL", "http://sky-indexer.sky.svc.cluster.local:8000")
	if _, ok, _ := ContractSourcesFromEnv(); ok {
		t.Fatal("missing Payments URL must disable the feature")
	}
	t.Setenv("PAYMENTS_BASE_URL", "sky-payments:8000")
	if _, ok, _ := ContractSourcesFromEnv(); ok {
		t.Fatal("URL without scheme must disable the feature")
	}
	t.Setenv("PAYMENTS_BASE_URL", "http://sky-payments.payment.svc.cluster.local:8000")
	t.Setenv("SKY_INDEXER_BASE_URL", "")
	if _, ok, _ := ContractSourcesFromEnv(); ok {
		t.Fatal("missing indexer URL must disable the feature: Coflnet customers would get not-found mails")
	}
}
