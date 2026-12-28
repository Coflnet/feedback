package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// callConfirmation posts a JSON body to /api/legal-action/cancellation<path>.
func callConfirmation(t *testing.T, handler *cancellationConfirmationHandler, path, body string) (int, string) {
	t.Helper()
	response := sendConfirmation(t, handler, http.MethodPost, path, body, nil)
	return response.StatusCode, readBody(t, response)
}

func sendConfirmation(t *testing.T, handler *cancellationConfirmationHandler, method, path, body string, headers map[string]string) *http.Response {
	t.Helper()
	app := newFiberApp()
	registerCancellationConfirmation(app, handler)
	request := httptest.NewRequest(method, "/api/legal-action/cancellation"+path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := app.Test(request, -1)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func readBody(t *testing.T, response *http.Response) string {
	t.Helper()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func tokenBody(token string, ids ...string) string {
	body, _ := json.Marshal(confirmationRequest{Token: token, ContractIDs: ids})
	return string(body)
}

func awaitingHarness(t *testing.T) *cancellationHarness {
	t.Helper()
	ending := renewingContract("sub_end", "stripe")
	endsAt := cancellationNow.Add(5 * 24 * time.Hour)
	ending.Status, ending.EndsAt = "cancelled", &endsAt
	h := newCancellationHarness(newCancellationAction(), newFakeSource(renewingContract("sub_1", "stripe"), ending))
	h.awaitConfirmation(t)
	return h
}

func TestViewShowsContractsWithoutPersonalData(t *testing.T) {
	h := awaitingHarness(t)

	status, body := callConfirmation(t, h.handler, "/view", tokenBody(h.token(t)))

	if status != 200 {
		t.Fatalf("view answered %d %s", status, body)
	}
	want := `{"reference":"LA-cancel","receivedAt":"2026-12-13T11:59:00Z","language":"en","status":"awaiting_confirmation","contracts":[` +
		`{"id":"c1","service":"SkyCofl","product":"Premium","provider":"stripe","state":"renewing","renewsAt":"2027-01-02T12:00:00Z","endsAt":null,"selectable":true,"notSelected":false},` +
		`{"id":"c2","service":"SkyCofl","product":"Premium","provider":"stripe","state":"ending","renewsAt":null,"endsAt":"2026-12-18T12:00:00Z","selectable":false,"notSelected":false}]}`
	if body != want {
		t.Fatalf("view =\n%s\nwant\n%s", body, want)
	}
	for _, private := range []string{testCustomer, "acct-9137", "sub_1", "plan_", "Jane"} {
		if strings.Contains(body, private) {
			t.Fatalf("view exposes %q", private)
		}
	}
}

func TestUnknownExpiredAndMalformedTokensLookIdentical(t *testing.T) {
	h := awaitingHarness(t)
	valid := h.token(t)
	unknown, _, _ := newConfirmationToken()

	expiredHarness := awaitingHarness(t)
	expiredToken := expiredHarness.token(t)
	expiredHarness.clock = cancellationNow.Add(30 * 24 * time.Hour)

	cases := []struct {
		name    string
		handler *cancellationConfirmationHandler
		token   string
	}{
		{"unknown", h.handler, unknown},
		{"malformed", h.handler, valid[:42] + "!"},
		{"too short", h.handler, "abc"},
		{"empty", h.handler, ""},
		{"expired", expiredHarness.handler, expiredToken},
	}
	for _, test := range cases {
		for _, path := range []string{"/view", "/confirm", "/reject"} {
			response := sendConfirmation(t, test.handler, http.MethodPost, path, tokenBody(test.token, "c1"), nil)
			body := readBody(t, response)
			if response.StatusCode != 404 || body != `{"error":"not_found"}` || response.Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("%s %s: %d %s cache=%q", test.name, path, response.StatusCode, body, response.Header.Get("Cache-Control"))
			}
		}
	}
}

func TestConfirmValidatesSelection(t *testing.T) {
	h := awaitingHarness(t)
	token := h.token(t)
	for name, ids := range map[string][]string{
		"empty":          {},
		"unknown id":     {"c9"},
		"not selectable": {"c2"},
		"one invalid":    {"c1", "c2"},
	} {
		status, body := callConfirmation(t, h.handler, "/confirm", tokenBody(token, ids...))
		if status != 400 || body != `{"error":"invalid_selection"}` {
			t.Fatalf("%s: %d %s", name, status, body)
		}
	}
	if h.store.snapshot().Status != jobAwaitingConfirmation {
		t.Fatal("an invalid selection must not decide")
	}
}

func TestDecisionIsSingleUseButViewStaysAvailable(t *testing.T) {
	h := awaitingHarness(t)
	token := h.token(t)

	status, body := callConfirmation(t, h.handler, "/confirm", tokenBody(token, "c1", "c1"))
	if status != 202 || body != `{"status":"confirmed"}` {
		t.Fatalf("confirm: %d %s", status, body)
	}
	if selected := h.store.snapshot().Selected; selected != `["c1"]` {
		t.Fatalf("selected = %s", selected)
	}
	for _, path := range []string{"/confirm", "/reject"} {
		if status, body := callConfirmation(t, h.handler, path, tokenBody(token, "c1")); status != 409 || body != `{"error":"already_decided"}` {
			t.Fatalf("%s after confirm: %d %s", path, status, body)
		}
	}
	h.runAt(cancellationNow.Add(time.Minute))

	status, body = callConfirmation(t, h.handler, "/view", tokenBody(token))
	if status != 200 || !strings.Contains(body, `"status":"done"`) ||
		!strings.Contains(body, `{"id":"c1","service":"SkyCofl","product":"Premium","provider":"stripe","state":"cancelled","renewsAt":null,"endsAt":"2027-01-02T12:00:00Z","selectable":false,"notSelected":false}`) {
		t.Fatalf("view after processing: %d %s", status, body)
	}
}

func TestRejectAfterRejectIsConflict(t *testing.T) {
	h := awaitingHarness(t)
	token := h.token(t)
	callConfirmation(t, h.handler, "/reject", tokenBody(token))
	if status, _ := callConfirmation(t, h.handler, "/reject", tokenBody(token)); status != 409 {
		t.Fatalf("second reject answered %d", status)
	}
	if status, body := callConfirmation(t, h.handler, "/view", tokenBody(token)); status != 200 || !strings.Contains(body, `"status":"rejected"`) {
		t.Fatalf("view after reject: %d %s", status, body)
	}
}

func TestConfirmationRejectsBadBodies(t *testing.T) {
	h := awaitingHarness(t)
	if status, body := callConfirmation(t, h.handler, "/view", `{"token":`); status != 400 || body != `{"error":"invalid_request"}` {
		t.Fatalf("malformed JSON: %d %s", status, body)
	}
	huge := `{"token":"` + strings.Repeat("a", confirmationBodyLimit) + `"}`
	if status, _ := callConfirmation(t, h.handler, "/view", huge); status != 413 {
		t.Fatalf("oversized body answered %d", status)
	}
}

func TestConfirmationIsRateLimitedPerToken(t *testing.T) {
	h := awaitingHarness(t)
	body := tokenBody(h.token(t))
	for request := 0; request < confirmationRequestsPerToken; request++ {
		if status, _ := callConfirmation(t, h.handler, "/view", body); status != 200 {
			t.Fatalf("request %d answered %d", request, status)
		}
	}
	if status, reply := callConfirmation(t, h.handler, "/view", body); status != 429 || reply != `{"error":"rate_limited"}` {
		t.Fatalf("over the limit: %d %s", status, reply)
	}
	other, _, _ := newConfirmationToken()
	if status, _ := callConfirmation(t, h.handler, "/view", tokenBody(other)); status != 404 {
		t.Fatal("another token must not share the per-token limit")
	}
	h.clock = h.clock.Add(confirmationRateWindow)
	if status, _ := callConfirmation(t, h.handler, "/view", body); status != 200 {
		t.Fatal("the limit must reset with the window")
	}
}

func TestConfirmationPreflightAllowsTheLandingPage(t *testing.T) {
	h := awaitingHarness(t)
	for _, origin := range []string{"https://coflnet.com", "https://www.coflnet.com"} {
		for _, path := range []string{"/view", "/confirm", "/reject"} {
			response := sendConfirmation(t, h.handler, http.MethodOptions, path, "", map[string]string{
				"Origin":                         origin,
				"Access-Control-Request-Method":  "POST",
				"Access-Control-Request-Headers": "content-type",
			})
			headers := response.Header
			if response.StatusCode != http.StatusNoContent || headers.Get("Access-Control-Allow-Origin") != origin ||
				!strings.Contains(headers.Get("Access-Control-Allow-Methods"), "POST") ||
				!allowsContentType(headers.Get("Access-Control-Allow-Headers")) ||
				headers.Get("Access-Control-Allow-Credentials") == "true" {
				t.Fatalf("%s %s preflight: %d %v", origin, path, response.StatusCode, headers)
			}
		}
	}
	response := sendConfirmation(t, h.handler, http.MethodOptions, "/view", "", map[string]string{
		"Origin": "https://evil.example", "Access-Control-Request-Method": "POST",
	})
	if response.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("other origins must not be allowed")
	}
}

func allowsContentType(allowed string) bool {
	allowed = strings.ToLower(allowed)
	return allowed == "*" || strings.Contains(allowed, "content-type")
}

func TestConfirmationResponsesAllowTheLandingPageOrigin(t *testing.T) {
	h := awaitingHarness(t)
	response := sendConfirmation(t, h.handler, http.MethodPost, "/view", tokenBody(h.token(t)), map[string]string{"Origin": "https://coflnet.com"})
	if response.StatusCode != 200 || response.Header.Get("Access-Control-Allow-Origin") != "https://coflnet.com" {
		t.Fatalf("%d %v", response.StatusCode, response.Header)
	}
}

// viewAs calls /view as the client behind the given Cloudflare address.
func viewAs(t *testing.T, handler *cancellationConfirmationHandler, client, token string) int {
	t.Helper()
	response := sendConfirmation(t, handler, http.MethodPost, "/view", tokenBody(token), map[string]string{"CF-Connecting-IP": client})
	return response.StatusCode
}

func TestFloodOfUnknownTokensFromOneClientDoesNotLockOutAnother(t *testing.T) {
	h := awaitingHarness(t)
	limited := 0
	for request := 0; request < confirmationMissesPerClient+50; request++ {
		random, _, _ := newConfirmationToken()
		if viewAs(t, h.handler, "203.0.113.7", random) == 429 {
			limited++
		}
	}
	if limited != 50 {
		t.Fatalf("%d unknown tokens were limited, want 50", limited)
	}
	if status := viewAs(t, h.handler, "198.51.100.2", h.token(t)); status != 200 {
		t.Fatalf("a token never opened before was locked out by another client: %d", status)
	}
}

func TestTokenExpiringBeforeTheDecisionIsNotFound(t *testing.T) {
	h := awaitingHarness(t)
	token := h.token(t)
	h.store.beforeDecide = func() {
		h.store.mu.Lock()
		expired := h.clock
		h.store.job.TokenExpiresAt = &expired
		h.store.mu.Unlock()
	}
	if status, body := callConfirmation(t, h.handler, "/confirm", tokenBody(token, "c1")); status != 404 || body != `{"error":"not_found"}` {
		t.Fatalf("confirm with a token that just expired: %d %s", status, body)
	}
}
