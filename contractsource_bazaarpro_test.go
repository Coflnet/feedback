package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBazaarPro answers POST /internal/v1/payment-accounts and records what
// it was sent.
type fakeBazaarPro struct {
	mu       sync.Mutex
	respond  http.HandlerFunc
	requests []bazaarProRequest
}

type bazaarProRequest struct {
	method, path, contentType, authorization, body string
	hasAuthorization                               bool
}

func (b *fakeBazaarPro) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	b.mu.Lock()
	_, hasAuthorization := r.Header["Authorization"]
	b.requests = append(b.requests, bazaarProRequest{
		method: r.Method, path: r.URL.Path, contentType: r.Header.Get("Content-Type"),
		authorization: r.Header.Get("Authorization"), hasAuthorization: hasAuthorization, body: string(body),
	})
	respond := b.respond
	b.mu.Unlock()
	respond(w, r)
}

type bazaarProHarness struct {
	*sourceHarness
	bazaarPro *fakeBazaarPro
	server    *httptest.Server
}

// newBazaarProHarness configures every upstream through the environment, as
// in production; the indexer knows no account unless indexer says otherwise.
func newBazaarProHarness(t *testing.T, token string, indexer http.HandlerFunc, respond http.HandlerFunc) *bazaarProHarness {
	t.Helper()
	bazaarPro := &fakeBazaarPro{respond: respond}
	server := httptest.NewServer(http.HandlerFunc(bazaarPro.handler))
	t.Cleanup(server.Close)
	t.Setenv("BAZAARPRO_INTERNAL_URL", server.URL)
	t.Setenv("BAZAARPRO_INTERNAL_TOKEN", token)
	if indexer == nil {
		indexer = indexerNotFound()
	}
	return &bazaarProHarness{sourceHarness: newSourceHarness(t, indexer), bazaarPro: bazaarPro, server: server}
}

func bazaarProAccountsJSON(accounts string) http.HandlerFunc {
	return jsonHandler(http.StatusOK, `{"accounts":[`+accounts+`]}`)
}

func TestBazaarProResolverQueriesEveryAccountAndLabelsThem(t *testing.T) {
	h := newBazaarProHarness(t, "", nil, bazaarProAccountsJSON(
		`{"kind":"email","paymentUserId":"Jane@Example.com"},{"kind":"coflnet","paymentUserId":"77"}`))
	h.payments.lists["Jane@Example.com"] = `[{"externalId":"sub_1","providerSlug":"stripe","status":"active","product":{"slug":"pro","title":"Pro"}}]`
	h.payments.lists["77"] = `[
		{"externalId":"sub_2","providerSlug":"stripe","status":"active","product":{"slug":"l_bazaarpro","title":"BazaarPro"}},
		{"externalId":"sub_3","providerSlug":"paypal","status":"active","product":{"slug":"premium","title":"Premium"}}]`

	h.payments.lists["jane@example.com"] = `[{"externalId":"sub_4","providerSlug":"stripe","status":"active"}]`

	contracts, err := h.source.FindContracts(context.Background(), "Jane@Example.com")

	if err != nil || len(contracts) != 3 {
		t.Fatalf("contracts=%#v err=%v", contracts, err)
	}
	want := []struct{ external, account, kind, service string }{
		{"sub_1", "Jane@Example.com", accountBazaarProLogin, serviceBazaarPro},
		{"sub_2", "77", accountBazaarProLinked, serviceBazaarPro},
		{"sub_4", "jane@example.com", accountBazaarProEmail, serviceBazaarPro},
	}
	for index, expected := range want {
		got := contracts[index]
		if got.ExternalID != expected.external || got.Account != expected.account || got.AccountKind != expected.kind || got.Service != expected.service {
			t.Errorf("contract %d = %#v, want %#v", index, got, expected)
		}
	}
	request := h.bazaarPro.requests[0]
	if request.method != http.MethodPost || request.path != "/internal/v1/payment-accounts" ||
		!strings.HasPrefix(request.contentType, "application/json") || request.body != `{"email":"Jane@Example.com"}` {
		t.Fatalf("request = %#v", request)
	}
	if got := strings.Count(strings.Join(h.payments.requests, ","), "/u/Jane@Example.com"); got != 1 {
		t.Fatalf("the endpoint's email account and the guess must be listed once: %v", h.payments.requests)
	}
}

func TestBazaarProLinkedCoflnetAccountYieldsOnlyBazaarProPlans(t *testing.T) {
	h := newBazaarProHarness(t, "", nil, bazaarProAccountsJSON(`{"kind":"coflnet","paymentUserId":"77"}`))
	h.payments.lists["77"] = `[
		{"externalId":"sub_1","providerSlug":"stripe","status":"active","product":{"slug":"l_bazaarpro-year","title":"BazaarPro"}},
		{"externalId":"sub_2","providerSlug":"paypal","status":"active","product":{"slug":"premium","title":"Premium"}},
		{"externalId":"sub_3","providerSlug":"paypal","status":"active"}]`

	contracts, err := h.source.FindContracts(context.Background(), testCustomer)

	if err != nil || len(contracts) != 1 || contracts[0].ExternalID != "sub_1" || contracts[0].Service != serviceBazaarPro {
		t.Fatalf("an unverified BazaarPro login must not reach SkyCofl contracts: %#v %v", contracts, err)
	}
}

func TestDeletedBazaarProUserSubscriptionIsStillFound(t *testing.T) {
	h := newBazaarProHarness(t, "", nil, bazaarProAccountsJSON(``))
	h.payments.lists["Jane@Example.com"] = `[{"externalId":"sub_1","providerSlug":"stripe","status":"active","product":{"slug":"l_bazaarpro"}}]`

	contracts, err := h.source.FindContracts(context.Background(), "Jane@Example.com")

	if err != nil || len(contracts) != 1 || contracts[0].AccountKind != accountBazaarProEmail || contracts[0].Service != serviceBazaarPro {
		t.Fatalf("contracts=%#v err=%v", contracts, err)
	}
}

func TestBazaarProResolverEmptyListMeansNoAccount(t *testing.T) {
	h := newBazaarProHarness(t, "", nil, bazaarProAccountsJSON(``))

	contracts, err := h.source.FindContracts(context.Background(), testCustomer)

	if err != nil || len(contracts) != 0 {
		t.Fatalf("contracts=%v err=%v", contracts, err)
	}
	if want := []string{"GET /api/Subscription/u/" + testCustomer}; strings.Join(h.payments.requests, ",") != strings.Join(want, ",") {
		t.Fatalf("only the email guess may be listed: %v", h.payments.requests)
	}
}

func TestBazaarProResolverFailuresAreUpstreamErrors(t *testing.T) {
	tests := []struct {
		name    string
		respond http.HandlerFunc
		kind    []any
	}{
		{"unauthorized", jsonHandler(http.StatusUnauthorized, `{"error":"unauthorized"}`), []any{"service", "bazaarpro", "status", "401"}},
		{"unavailable", jsonHandler(http.StatusServiceUnavailable, `{"error":"unavailable"}`), []any{"service", "bazaarpro", "status", "503"}},
		{"invalid request", jsonHandler(http.StatusBadRequest, `{"error":"invalid_request"}`), []any{"service", "bazaarpro", "status", "400"}},
		{"wrong base URL", jsonHandler(http.StatusNotFound, ``), []any{"service", "bazaarpro", "status", "404"}},
		{"null list", jsonHandler(http.StatusOK, `{"accounts":null}`), []any{"kind", "bazaarpro_contract"}},
		{"missing list", jsonHandler(http.StatusOK, `{}`), []any{"kind", "bazaarpro_contract"}},
		{"unknown kind", bazaarProAccountsJSON(`{"kind":"discord","paymentUserId":"1"}`), []any{"kind", "bazaarpro_contract"}},
		{"empty id", bazaarProAccountsJSON(`{"kind":"email","paymentUserId":""}`), []any{"kind", "bazaarpro_contract"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newBazaarProHarness(t, "", nil, test.respond)

			contracts, err := h.source.FindContracts(context.Background(), testCustomer)

			if err == nil || contracts != nil {
				t.Fatalf("a failure must never look like no contracts: %v %v", contracts, err)
			}
			if kind := upstreamErrorKind(err); len(kind) != len(test.kind) || kind[1] != test.kind[1] || kind[len(kind)-1] != test.kind[len(test.kind)-1] {
				t.Fatalf("kind = %v, want %v", kind, test.kind)
			}
		})
	}
}

func TestBazaarProResolverTimeoutIsAnUpstreamError(t *testing.T) {
	release := make(chan struct{})
	h := newBazaarProHarness(t, "", nil, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	t.Cleanup(func() { close(release) })
	resolver, err := newBazaarProAccountResolver(h.server.URL, "", &http.Client{Timeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	h.source.resolvers[1] = resolver

	_, err = h.source.FindContracts(context.Background(), testCustomer)

	if err == nil || upstreamErrorKind(err)[1] != "timeout" {
		t.Fatalf("err = %v kind = %v", err, upstreamErrorKind(err))
	}
}

func TestBazaarProFailureRetriesTheLookupSilently(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusServiceUnavailable} {
		h := newBazaarProHarness(t, "secret", nil, jsonHandler(status, `{"error":"x"}`))
		store := newCancellationStore(newCancellationAction())
		mailer := &recordingCancellationMailer{}
		worker := NewLegalCancellationWorker(store, ContractSources{h.source}, mailer, "https://coflnet.com")

		worker.ProcessOnce(context.Background(), cancellationNow)

		job := store.snapshot()
		if job.Status != jobPending || !job.NextAttemptAt.After(cancellationNow) || len(mailer.order) != 0 {
			t.Fatalf("HTTP %d: job=%#v mails=%v", status, job, mailer.order)
		}
	}
}

func TestBazaarProTokenIsSentOnlyWhenConfigured(t *testing.T) {
	withToken := newBazaarProHarness(t, "s3cret", nil, bazaarProAccountsJSON(``))
	if _, err := withToken.source.FindContracts(context.Background(), testCustomer); err != nil {
		t.Fatal(err)
	}
	if got := withToken.bazaarPro.requests[0].authorization; got != "Bearer s3cret" {
		t.Fatalf("Authorization = %q", got)
	}

	withoutToken := newBazaarProHarness(t, "", nil, bazaarProAccountsJSON(``))
	if _, err := withoutToken.source.FindContracts(context.Background(), testCustomer); err != nil {
		t.Fatal(err)
	}
	if withoutToken.bazaarPro.requests[0].hasAuthorization {
		t.Fatal("no Authorization header may be sent without a token")
	}
}

func TestBazaarProAndIndexerAccountsAreDeduplicated(t *testing.T) {
	h := newBazaarProHarness(t, "", indexerUser("42", testCustomer), bazaarProAccountsJSON(
		`{"kind":"coflnet","paymentUserId":"42"},{"kind":"email","paymentUserId":"`+testCustomer+`"}`))
	h.payments.lists["42"] = `[{"externalId":"sub_1","providerSlug":"stripe","status":"active","product":{"slug":"l_bazaarpro"}},
		{"externalId":"sub_9","providerSlug":"stripe","status":"active","product":{"slug":"premium"}}]`
	h.payments.lists[testCustomer] = `[{"externalId":"sub_1","providerSlug":"stripe","status":"active"},
		{"externalId":"sub_2","providerSlug":"stripe","status":"active"}]`

	contracts, err := h.source.FindContracts(context.Background(), testCustomer)

	if err != nil || len(contracts) != 3 {
		t.Fatalf("contracts=%#v err=%v", contracts, err)
	}
	if contracts[0].AccountKind != accountCoflnet || contracts[1].ExternalID != "sub_9" || contracts[1].Service != serviceSkyCofl ||
		contracts[2].AccountKind != accountBazaarProLogin {
		t.Fatalf("the account the address itself holds must win with its full listing: %#v", contracts)
	}
	if got := strings.Count(strings.Join(h.payments.requests, ","), "/u/42"); got != 1 {
		t.Fatalf("account 42 listed %d times: %v", got, h.payments.requests)
	}
}

func TestBazaarProResolverFromEnv(t *testing.T) {
	t.Setenv("PAYMENTS_BASE_URL", "http://sky-payments.payment.svc.cluster.local:8000")
	t.Setenv("SKY_INDEXER_BASE_URL", "http://sky-indexer.sky.svc.cluster.local:8000")

	t.Setenv("BAZAARPRO_INTERNAL_URL", "")
	if resolver := bazaarProResolverOf(t); resolver != (bazaarProEmailResolver{}) {
		t.Fatalf("without the URL the email guess is the fallback, got %T", resolver)
	}
	t.Setenv("BAZAARPRO_INTERNAL_URL", "http://skyblock-bz-skyblock-bz-bazaarproapi-internal.skyblock-bz.svc.cluster.local:3002")
	if resolver, ok := bazaarProResolverOf(t).(*bazaarProAccountResolver); !ok || resolver == nil {
		t.Fatal("with the URL the endpoint must be the BazaarPro resolver")
	}
	t.Setenv("BAZAARPRO_INTERNAL_URL", "bazaarpro:3001")
	if _, ok, err := ContractSourcesFromEnv(); ok || !errors.Is(err, errInvalidBazaarProURL) {
		t.Fatalf("an invalid URL must not fall back silently: ok=%v err=%v", ok, err)
	}
}

func bazaarProResolverOf(t *testing.T) accountResolver {
	t.Helper()
	sources, ok, err := ContractSourcesFromEnv()
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	return sources[0].(*paymentsContractSource).resolvers[1]
}

func TestStaffMailMarksAccountsReachedThroughTheBazaarProLogin(t *testing.T) {
	for _, kind := range []string{accountBazaarProEmail, accountBazaarProLogin, accountBazaarProLinked} {
		lines := staffContractLines([]Contract{{AccountKind: kind}})
		if !strings.Contains(lines[0], "found via the BazaarPro login email (unverified at signup)") {
			t.Fatalf("%s not marked: %s", kind, lines[0])
		}
	}
	if lines := staffContractLines([]Contract{{AccountKind: accountCoflnet}}); strings.Contains(lines[0], "BazaarPro login") {
		t.Fatalf("Coflnet account marked: %s", lines[0])
	}
}

func TestBazaarProUnauthorizedIsLoggedAsMisconfigurationWithoutSecrets(t *testing.T) {
	h := newBazaarProHarness(t, "s3cret", nil, jsonHandler(http.StatusUnauthorized, `{"error":"unauthorized"}`))
	logs := captureLogs(t)
	store := newCancellationStore(newCancellationAction())
	worker := NewLegalCancellationWorker(store, ContractSources{h.source}, &recordingCancellationMailer{}, "https://coflnet.com")

	worker.ProcessOnce(context.Background(), cancellationNow)

	assertContainsAll(t, logs.String(), "BazaarPro internal API refused the credentials", "status=401")
	assertContainsNone(t, logs.String(), "s3cret", testCustomer)
}

func TestBazaarProUnauthorizedLogIsRateLimited(t *testing.T) {
	h := newBazaarProHarness(t, "", nil, jsonHandler(http.StatusUnauthorized, `{"error":"unauthorized"}`))
	resolver := h.source.resolvers[1].(*bazaarProAccountResolver)
	clock := cancellationNow
	resolver.now = func() time.Time { return clock }
	logs := captureLogs(t)
	countLogs := func() int { return strings.Count(logs.String(), "refused the credentials") }

	for _, advance := range []time.Duration{0, time.Minute, unauthorizedLogInterval - 2*time.Minute} {
		clock = clock.Add(advance)
		if _, err := resolver.ResolveAccounts(context.Background(), testCustomer); err == nil {
			t.Fatal("401 must fail the lookup")
		}
	}
	if countLogs() != 1 {
		t.Fatalf("logged %d times within the interval", countLogs())
	}
	clock = clock.Add(2 * time.Minute)
	_, _ = resolver.ResolveAccounts(context.Background(), testCustomer)
	if countLogs() != 2 {
		t.Fatalf("not logged again after the interval: %d", countLogs())
	}
}
