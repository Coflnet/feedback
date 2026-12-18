package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func assertContainsAll(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Fatalf("text lacks %q:\n%s", want, text)
		}
	}
}

func assertContainsNone(t *testing.T, text string, unwanted ...string) {
	t.Helper()
	for _, value := range unwanted {
		if strings.Contains(text, value) {
			t.Fatalf("text contains %q:\n%s", value, text)
		}
	}
}

func mailContracts() []Contract {
	renewsAt := time.Date(2027, 1, 9, 17, 30, 0, 0, time.UTC)
	endsAt := time.Date(2027, 2, 1, 4, 0, 0, 0, time.UTC)
	return []Contract{
		{ID: "c1", Service: serviceBazaarPro, Product: "BazaarPro Monthly", Provider: "stripe", Status: "active",
			RenewsAt: &renewsAt, Country: "US", Region: "NY", State: contractRenewing, Account: "acct-9137", ExternalID: "sub_1"},
		{ID: "c2", Service: serviceSkyCofl, Provider: "paypal", PlanID: "P-1", Status: "cancelled", EndsAt: &endsAt,
			Country: "US", Region: "NY", State: contractEnding},
	}
}

func confirmationJob() LegalCancellationJob {
	expiresAt := cancellationNow.Add(confirmationTokenTTL)
	fallbackAt := cancellationNow.Add(staffFallbackDelay)
	return LegalCancellationJob{Status: jobAwaitingConfirmation, TokenExpiresAt: &expiresAt, StaffFallbackAt: &fallbackAt}
}

func TestConfirmationMailEnglish(t *testing.T) {
	action := newCancellationAction()
	link := confirmationLink("https://coflnet.com", "en", "TOKEN")
	email := confirmationCustomerEmail(action, confirmationJob(), mailContracts(), link, strings.Repeat("ab", 32))

	if email.Subject != "Please review cancellation request LA-cancel" || email.ReplyTo != supportEmail ||
		email.MessageID != "LA-cancel-cancellation-confirm-abababababab" {
		t.Fatalf("email = %#v", email)
	}
	assertContainsAll(t, email.Body,
		"we received a cancellation request submitted with this contact address under reference LA-cancel on 13 December 2026, 06:59 (America/New_York) (11:59 UTC).",
		"- BazaarPro Monthly (BazaarPro, Stripe): renews on 9 January 2027, 12:30 (America/New_York) (17:30 UTC)",
		"- SkyCofl (PayPal, plan reference P-1): already cancelled, the contract ends on 31 January 2027, 23:00 (America/New_York) (1 February 2027, 04:00 UTC)",
		"Your cancellation is effective as of its receipt; you do not need to do anything for it to be valid.",
		"https://coflnet.com/cancel-contract/confirm#t=TOKEN",
		"Otherwise our staff will process your cancellation. The link is valid until 12 January 2027, 07:00 (America/New_York) (12:00 UTC).",
		`choose "I did not submit this cancellation"`,
	)
	assertContainsNone(t, email.Body, "acct-9137", "sub_1", "becomes effective once", "only valid")
}

func TestConfirmationMailGerman(t *testing.T) {
	action := newCancellationAction()
	action.Language = "de"
	contracts := mailContracts()
	for index := range contracts {
		contracts[index].Country, contracts[index].Region = "AT", ""
	}
	link := confirmationLink("https://coflnet.com", "de", "TOKEN")
	email := confirmationCustomerEmail(action, confirmationJob(), contracts, link, strings.Repeat("ab", 32))

	assertContainsAll(t, email.Subject, "Bitte prüfen Sie die Kündigungserklärung LA-cancel")
	assertContainsAll(t, email.Body,
		"Guten Tag,",
		"am 13.12.2026, 12:59 Uhr (Europe/Vienna) (11:59 UTC) eine Kündigungserklärung erhalten, in der diese Kontaktadresse angegeben wurde.",
		"- BazaarPro Monthly (BazaarPro, Stripe): verlängert sich am 09.01.2027, 18:30 Uhr (Europe/Vienna) (17:30 UTC)",
		"Ihre Kündigung ist mit dem Zugang bei uns wirksam; dafür müssen Sie nichts weiter tun.",
		"https://coflnet.com/de/cancel-contract/confirm#t=TOKEN",
		"„Ich habe diese Kündigung nicht abgegeben“",
		"Mit freundlichen Grüßen",
	)
}

func TestReceivedTimeIsUTCWhenContractsDisagree(t *testing.T) {
	contracts := mailContracts()
	contracts[1].Country = "DE"
	email := confirmationCustomerEmail(newCancellationAction(), confirmationJob(), contracts, "link", strings.Repeat("ab", 32))
	assertContainsAll(t, email.Body, "on 13 December 2026, 11:59 (UTC).", "ends on 1 February 2027, 05:00 (Europe/Berlin) (04:00 UTC)")
}

func TestResultMailEnglishAndGerman(t *testing.T) {
	endsAt := time.Date(2027, 1, 9, 17, 30, 0, 0, time.UTC)
	result := cancellationResult{Outcome: jobManualReview, Contracts: []Contract{
		{ID: "c1", Service: serviceSkyCofl, Product: "Premium", Provider: "stripe", EndsAt: &endsAt, CanResume: true, State: contractCancelled, Processed: true},
		{ID: "c2", Service: serviceSkyCofl, Product: "Premium", Provider: "paypal", EndsAt: &endsAt, State: contractCancelled, Processed: true},
		{ID: "c3", Service: serviceBazaarPro, Product: "Pro", Provider: "stripe", State: contractManualReview, Reason: reasonRequestedDate, Processed: true},
	}}
	action := newCancellationAction()
	email := resultCustomerEmail(action, result)
	if email.Subject != "Your cancellation LA-cancel" || email.MessageID != "LA-cancel-cancellation-result" {
		t.Fatalf("email = %#v", email)
	}
	assertContainsAll(t, email.Body,
		"this is the status of your cancellation with reference LA-cancel:",
		"- Premium (SkyCofl, Stripe): cancelled, the contract ends on 9 January 2027, 17:30 (UTC). If this was a mistake, you can resume",
		"- Premium (SkyCofl, PayPal): cancelled, the contract ends on 9 January 2027, 17:30 (UTC)\n",
		"- Pro (BazaarPro, Stripe): our staff will process the cancellation of this contract and contact you",
	)
	action.Language = "de"
	assertContainsAll(t, resultCustomerEmail(action, result).Body,
		"hier der Stand Ihrer Kündigung mit der Referenz LA-cancel:",
		"gekündigt, der Vertrag endet am 09.01.2027, 17:30 Uhr (UTC). Falls die Kündigung ein Versehen war",
		"die Kündigung dieses Vertrags bearbeiten unsere Mitarbeiter",
	)
}

func TestExtraordinaryResultMail(t *testing.T) {
	action := newCancellationAction()
	action.TerminationType = "extraordinary"
	action.Language = "de"
	googlePlayOnly := cancellationResult{Outcome: jobDone, Contracts: []Contract{{Provider: "googleplay", State: contractGooglePlay}}}
	body := resultCustomerEmail(action, googlePlayOnly).Body
	assertContainsAll(t, body, "prüfen unsere Mitarbeiter; wir melden uns")
	assertContainsNone(t, body, "zum Ende des laufenden Abrechnungszeitraums gekündigt")
}

func TestNotFoundMailDoesNotClaimCertainty(t *testing.T) {
	action := newCancellationAction()
	email := notFoundCustomerEmail(action)
	assertContainsAll(t, email.Body, "submitted with this contact address under reference LA-cancel",
		"we could not find an active subscription for this address in our systems",
		"please contact "+supportEmail+" and mention the reference LA-cancel")
	action.Language = "de"
	assertContainsAll(t, notFoundCustomerEmail(action).Body, "konnten wir in unseren Systemen jedoch kein aktives Abonnement finden")
}

func TestStaffMailsListContractsAndInstructions(t *testing.T) {
	action := newCancellationAction()
	job := confirmationJob()
	awaiting := awaitingStaffEmail(action, job, mailContracts(), *job.StaffFallbackAt)
	if awaiting.ReplyTo != testCustomer || awaiting.MessageID != "LA-cancel-cancellation-staff" {
		t.Fatalf("email = %#v", awaiting)
	}
	assertContainsAll(t, awaiting.Body,
		"- c1 renewing: service BazaarPro, provider Stripe, product \"BazaarPro Monthly\", plan , subscription sub_1, Payments user acct-9137",
		"renews 2027-01-09T17:30:00Z", "checkout US/NY",
		"If it is neither confirmed nor rejected by about 2026-12-16T12:00:00Z",
	)
	assertContainsAll(t, fallbackStaffEmail(action, job, mailContracts()).Subject, "unconfirmed cancellation, process manually")
	job.Contracts = mustJSON(t, mailContracts())
	assertContainsAll(t, rejectedStaffEmail(action, job).Body, "did not submit this cancellation", "c1 renewing")
}

func TestResultRendersIdenticallyFromStoredResult(t *testing.T) {
	action := newCancellationAction()
	original := cancellationResult{Outcome: jobDone, Contracts: mailContracts()}
	var stored cancellationResult
	if err := json.Unmarshal([]byte(mustJSON(t, original)), &stored); err != nil {
		t.Fatal(err)
	}
	job := LegalCancellationJob{Status: jobDone}
	if resultCustomerEmail(action, original) != resultCustomerEmail(action, stored) ||
		resultStaffEmail(action, job, original) != resultStaffEmail(action, job, stored) {
		t.Fatal("the stored result renders different text")
	}
}

func TestCancellationMailHeadersOverSMTP(t *testing.T) {
	server := newFakeSMTPServer(t)
	mailer := server.mailer(t)
	action := newCancellationAction()
	action.ContractIdentifier = "Account\r\nStatus: details supplied by sender"
	if err := mailer.SendCancellationCustomer(action, notFoundCustomerEmail(action)); err != nil {
		t.Fatal(err)
	}
	if err := mailer.SendCancellationStaff(notFoundStaffEmail(action, LegalCancellationJob{Status: jobNotFound}, lookupCoverage{})); err != nil {
		t.Fatal(err)
	}
	transactions := server.transactions()
	if len(transactions) != 2 || transactions[0].rcpts[0] != testCustomer || transactions[1].rcpts[0] != testInbox {
		t.Fatalf("transactions = %#v", transactions)
	}
	assertContainsAll(t, transactions[0].data, "To: <"+testCustomer+">", "Reply-To: <"+supportEmail+">", "Message-ID: <LA-cancel-cancellation@coflnet.com>")
	assertContainsNone(t, transactions[0].data, "Cc:")
	assertContainsAll(t, transactions[1].data, "To: <"+testInbox+">", "Reply-To: <"+testCustomer+">",
		"Subject: Coflnet legal action LA-cancel: no active contract found",
		"Coflnet did not verify the submitter's identity or control of the contact address.",
		"Contract identifier provided through the form:\n  | Account\n  | Status: details supplied by sender\nStatus: "+jobNotFound)
	assertContainsNone(t, transactions[0].data, "details supplied by sender")
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestStaffMailMarksTheBazaarProEmailAccount(t *testing.T) {
	contracts := mailContracts()
	contracts[0].AccountKind = accountBazaarProEmail
	contracts[1].AccountKind = accountCoflnet
	lines := staffContractLines(contracts)
	if !strings.Contains(lines[0], "found via the BazaarPro login email (unverified at signup)") ||
		strings.Contains(lines[1], "BazaarPro login email") {
		t.Fatalf("lines = %v", lines)
	}
}

func TestGooglePlayWordingGerman(t *testing.T) {
	action := newCancellationAction()
	action.Language = "de"
	result := cancellationResult{Outcome: jobManualReview, Contracts: []Contract{{Provider: "googleplay", State: contractGooglePlay}}}
	assertContainsAll(t, resultCustomerEmail(action, result).Body,
		"über Google Play abgeschlossen; wir kümmern uns darum, Sie können es aber auch selbst in Google Play kündigen: "+googlePlaySubscriptions)
}
