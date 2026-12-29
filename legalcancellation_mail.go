package main

import (
	"fmt"
	"net/mail"
	"strings"
	"time"
)

const (
	supportEmail            = "support@coflnet.com"
	googlePlaySubscriptions = "https://play.google.com/store/account/subscriptions"
)

// cancellationEmail is a rendered mail; the mailer adds the addresses.
type cancellationEmail struct {
	Subject   string
	MessageID string
	Body      string
	// ReplyTo of staff mails is the customer, of customer mails support.
	ReplyTo string
}

// CancellationMailer delivers the mails of automatic cancellation processing.
type CancellationMailer interface {
	SendCancellationStaff(cancellationEmail) error
	SendCancellationCustomer(*LegalAction, cancellationEmail) error
}

// SendCancellationStaff informs the legal inbox, with the customer as Reply-To.
func (m *SMTPReceiptMailer) SendCancellationStaff(email cancellationEmail) error {
	message := plainTextEmail(m.config.From, m.inbox, mail.Address{}, mail.Address{Address: email.ReplyTo},
		email.Subject, email.MessageID, email.Body)
	return m.send([]string{m.inbox.Address}, message)
}

// SendCancellationCustomer informs the customer, with support as Reply-To.
func (m *SMTPReceiptMailer) SendCancellationCustomer(action *LegalAction, email cancellationEmail) error {
	message := plainTextEmail(m.config.From, mail.Address{Address: action.Email}, mail.Address{},
		mail.Address{Address: email.ReplyTo}, email.Subject, email.MessageID, email.Body)
	return m.send([]string{action.Email}, message)
}

// cancellationTexts holds one language's wording of the customer mails.
type cancellationTexts struct {
	greeting, questions, closing                    string
	notFoundSubject, notFound, notFoundContact      string
	confirmSubject, received, foundIntro, effective string
	confirmLink, confirmFallback, notSubmitted      string
	resultSubject, resultIntro                      string
	renews, renewing, ending, cancelled, resumable  string
	googlePlay, manualReview, failed, notSelected   string
	ended                                           string
	extraordinaryCancelled, extraordinaryReviewOnly string
	planReference                                   string
	withdrawalSubject, withdrawalStopped            string
	withdrawalNext                                  string
}

var cancellationTextsEN = cancellationTexts{
	greeting:        "Hello,",
	questions:       "If you have any questions, reply to this email or write to " + supportEmail + ".",
	closing:         "Kind regards\nCoflnet GmbH",
	notFoundSubject: "Cancellation request %s",
	notFound:        "we received a cancellation request submitted with this contact address under reference %s. However, we could not find an active subscription for this address in our systems.",
	notFoundContact: "If you do have a contract with us, please contact " + supportEmail + " and mention the reference %s. Please include more information so we can find your contract, for example the email address used for the purchase, your Minecraft name, or the transaction or order ID.",
	confirmSubject:  "Please review cancellation request %s",
	received:        "we received a cancellation request submitted with this contact address under reference %s on %s.",
	foundIntro:      "We found the following contracts for this email address:",
	effective:       "Your cancellation is effective as of its receipt; you do not need to do anything for it to be valid. If you confirm it with the following link, we can carry it out immediately, and you can choose which of the contracts above it concerns:",
	confirmLink:     "%s",
	confirmFallback: "Otherwise our staff will process your cancellation. The link is valid until %s.",
	notSubmitted:    "If you did not submit this cancellation, please open the link and choose \"I did not submit this cancellation\".",
	resultSubject:   "Your cancellation %s",
	resultIntro:     "this is the status of your cancellation with reference %s:",
	renews:          "renews on %s",
	renewing:        "renewing",
	ending:          "already cancelled, the contract ends on %s",
	cancelled:       "cancelled, the contract ends on %s",
	resumable:       "If this was a mistake, you can resume the subscription from your account before that date.",
	googlePlay:      "purchased through Google Play; we will take care of it, and you can also cancel it yourself in Google Play: " + googlePlaySubscriptions,
	ended:           "the contract has already ended",
	manualReview:    "our staff will process the cancellation of this contract and contact you",
	failed:          "we could not cancel this contract automatically; our staff will process its cancellation and contact you",
	notSelected:     "not selected by you, the contract continues",
	extraordinaryCancelled: "You declared an extraordinary termination. We have cancelled the subscription at the end of the current billing period. " +
		"Our staff will review your request for extraordinary (immediate) termination separately and contact you.",
	extraordinaryReviewOnly: "You declared an extraordinary termination. Our staff will review your request for extraordinary (immediate) termination and contact you.",
	planReference:           "plan reference",
	withdrawalSubject:       "Your withdrawal declaration %s",
	withdrawalStopped:       "we have received the withdrawal declaration with reference %s. We have stopped the automatic renewal of the following contract, so no further payment will be collected for it:",
	withdrawalNext:          "This email is only about the renewal. Our staff will process the withdrawal itself, including any refund, separately and contact you.",
}

var cancellationTextsDE = cancellationTexts{
	greeting:        "Guten Tag,",
	questions:       "Bei Fragen antworten Sie einfach auf diese E-Mail oder schreiben Sie an " + supportEmail + ".",
	closing:         "Mit freundlichen Grüßen\nCoflnet GmbH",
	notFoundSubject: "Kündigungserklärung %s",
	notFound:        "wir haben unter der Referenz %s eine Kündigungserklärung erhalten, in der diese Kontaktadresse angegeben wurde. Zu dieser Adresse konnten wir in unseren Systemen jedoch kein aktives Abonnement finden.",
	notFoundContact: "Falls Sie einen Vertrag mit uns haben, wenden Sie sich bitte unter Angabe der Referenz %s an " + supportEmail + ". Bitte nennen Sie uns weitere Informationen, damit wir Ihren Vertrag finden können, zum Beispiel die beim Kauf verwendete E-Mail-Adresse, Ihren Minecraft-Namen oder die Transaktions- bzw. Bestellnummer.",
	confirmSubject:  "Bitte prüfen Sie die Kündigungserklärung %s",
	received:        "wir haben unter der Referenz %s am %s eine Kündigungserklärung erhalten, in der diese Kontaktadresse angegeben wurde.",
	foundIntro:      "Zu dieser E-Mail-Adresse haben wir folgende Verträge gefunden:",
	effective:       "Ihre Kündigung ist mit dem Zugang bei uns wirksam; dafür müssen Sie nichts weiter tun. Wenn Sie sie über den folgenden Link bestätigen, können wir sie sofort ausführen; dort wählen Sie auch, welche der oben genannten Verträge sie betrifft:",
	confirmLink:     "%s",
	confirmFallback: "Andernfalls bearbeiten unsere Mitarbeiter Ihre Kündigung. Der Link ist bis zum %s gültig.",
	notSubmitted:    "Falls Sie diese Kündigung nicht abgegeben haben, öffnen Sie bitte den Link und wählen Sie „Ich habe diese Kündigung nicht abgegeben“.",
	resultSubject:   "Ihre Kündigung %s",
	resultIntro:     "hier der Stand Ihrer Kündigung mit der Referenz %s:",
	renews:          "verlängert sich am %s",
	renewing:        "läuft weiter",
	ending:          "bereits gekündigt, der Vertrag endet am %s",
	cancelled:       "gekündigt, der Vertrag endet am %s",
	resumable:       "Falls die Kündigung ein Versehen war, können Sie das Abonnement bis zu diesem Zeitpunkt in Ihrem Konto fortsetzen.",
	googlePlay:      "über Google Play abgeschlossen; wir kümmern uns darum, Sie können es aber auch selbst in Google Play kündigen: " + googlePlaySubscriptions,
	ended:           "der Vertrag ist bereits beendet",
	manualReview:    "die Kündigung dieses Vertrags bearbeiten unsere Mitarbeiter; wir melden uns bei Ihnen",
	failed:          "diesen Vertrag konnten wir nicht automatisch kündigen; die Kündigung bearbeiten unsere Mitarbeiter, wir melden uns bei Ihnen",
	notSelected:     "von Ihnen nicht ausgewählt, der Vertrag läuft weiter",
	extraordinaryCancelled: "Sie haben eine außerordentliche Kündigung erklärt. Wir haben das Abonnement zum Ende des laufenden Abrechnungszeitraums gekündigt. " +
		"Ihren Wunsch nach außerordentlicher (sofortiger) Beendigung prüfen unsere Mitarbeiter gesondert; wir melden uns bei Ihnen.",
	extraordinaryReviewOnly: "Sie haben eine außerordentliche Kündigung erklärt. Ihren Wunsch nach außerordentlicher (sofortiger) Beendigung prüfen unsere Mitarbeiter; wir melden uns bei Ihnen.",
	planReference:           "Tarif-Referenz",
	withdrawalSubject:       "Ihre Widerrufserklärung %s",
	withdrawalStopped:       "wir haben die Widerrufserklärung mit der Referenz %s erhalten. Die automatische Verlängerung des folgenden Vertrags haben wir gestoppt; dafür wird keine weitere Zahlung eingezogen:",
	withdrawalNext:          "Diese E-Mail betrifft nur die Verlängerung. Den Widerruf selbst, einschließlich einer etwaigen Erstattung, bearbeiten unsere Mitarbeiter gesondert; wir melden uns bei Ihnen.",
}

func textsFor(language string) cancellationTexts {
	if language == "de" {
		return cancellationTextsDE
	}
	return cancellationTextsEN
}

func customerEmail(action *LegalAction, subject, messageSuffix string, paragraphs ...string) cancellationEmail {
	texts := textsFor(action.Language)
	all := append([]string{texts.greeting}, paragraphs...)
	all = append(all, texts.questions, texts.closing)
	return cancellationEmail{
		Subject:   subject,
		MessageID: action.Reference + messageSuffix,
		Body:      strings.Join(all, "\n\n"),
		ReplyTo:   supportEmail,
	}
}

func notFoundCustomerEmail(action *LegalAction) cancellationEmail {
	texts := textsFor(action.Language)
	return customerEmail(action, fmt.Sprintf(texts.notFoundSubject, action.Reference), "-cancellation",
		fmt.Sprintf(texts.notFound, action.Reference),
		fmt.Sprintf(texts.notFoundContact, action.Reference),
	)
}

// confirmationCustomerEmail asks the address owner to confirm. Its
// Message-ID changes with the token, so a resent mail is not hidden as a
// duplicate of one whose link no longer works.
func confirmationCustomerEmail(action *LegalAction, job LegalCancellationJob, contracts []Contract, link, tokenHash string) cancellationEmail {
	texts := textsFor(action.Language)
	zone := commonZone(contracts)
	expires := ""
	if job.TokenExpiresAt != nil {
		expires = formatZoned(*job.TokenExpiresAt, zone, action.Language)
	}
	return customerEmail(action, fmt.Sprintf(texts.confirmSubject, action.Reference),
		"-cancellation-confirm-"+tokenHash[:12],
		fmt.Sprintf(texts.received, action.Reference, formatZoned(action.ReceivedAt, zone, action.Language)),
		texts.foundIntro+"\n"+strings.Join(customerContractLines(texts, action.Language, contracts), "\n"),
		texts.effective+"\n"+fmt.Sprintf(texts.confirmLink, link),
		fmt.Sprintf(texts.confirmFallback, expires),
		texts.notSubmitted,
	)
}

func resultCustomerEmail(action *LegalAction, result cancellationResult) cancellationEmail {
	texts := textsFor(action.Language)
	paragraphs := []string{
		fmt.Sprintf(texts.resultIntro, action.Reference) + "\n" +
			strings.Join(customerContractLines(texts, action.Language, result.Contracts), "\n"),
	}
	if action.TerminationType == "extraordinary" {
		paragraphs = append(paragraphs, extraordinaryText(texts, result))
	}
	return customerEmail(action, fmt.Sprintf(texts.resultSubject, action.Reference), "-cancellation-result", paragraphs...)
}

func extraordinaryText(texts cancellationTexts, result cancellationResult) string {
	if hasState(result.Contracts, contractCancelled) {
		return texts.extraordinaryCancelled
	}
	return texts.extraordinaryReviewOnly
}

// hasState reports whether a contract the customer left selected is in state.
func hasState(contracts []Contract, state string) bool {
	for _, contract := range contracts {
		if contract.State == state && contract.Reason != reasonNotSelected {
			return true
		}
	}
	return false
}

// commonZone is the zone of the contracts when they agree, else UTC.
func commonZone(contracts []Contract) customerZone {
	if len(contracts) == 0 {
		return utcZone
	}
	zone := zoneForCheckout(contracts[0].Country, contracts[0].Region)
	for _, contract := range contracts[1:] {
		if zoneForCheckout(contract.Country, contract.Region).name != zone.name {
			return utcZone
		}
	}
	return zone
}

func customerContractLines(texts cancellationTexts, language string, contracts []Contract) []string {
	lines := make([]string, 0, len(contracts))
	for _, contract := range contracts {
		lines = append(lines, "- "+contractLabel(texts, contract)+": "+contractStatusText(texts, language, contract))
	}
	return lines
}

// contractLabel names the product (Payments' product title), the service
// and the provider: "Premium (SkyCofl, Stripe)". Without a title it names the
// service with the provider's plan reference instead.
func contractLabel(texts cancellationTexts, contract Contract) string {
	details := []string{providerName(contract.Provider)}
	if contract.Service != "" {
		details = append([]string{contract.Service}, details...)
	}
	if contract.Product != "" {
		return contract.Product + " (" + strings.Join(details, ", ") + ")"
	}
	if contract.PlanID != "" {
		details = append(details, texts.planReference+" "+contract.PlanID)
	}
	if len(details) == 1 {
		return details[0]
	}
	return details[0] + " (" + strings.Join(details[1:], ", ") + ")"
}

// contractStatusText renders each contract's dates in its own customer zone.
func contractStatusText(texts cancellationTexts, language string, contract Contract) string {
	zone := zoneForCheckout(contract.Country, contract.Region)
	// Ending and cancelled contracts always have an end date (classifySubscription).
	at := func(format string, t *time.Time) string {
		if t == nil {
			return fmt.Sprintf(format, "-")
		}
		return fmt.Sprintf(format, formatZoned(*t, zone, language))
	}
	switch contract.Reason {
	case reasonNotSelected:
		return texts.notSelected
	case reasonEnded:
		return texts.ended
	}
	switch contract.State {
	case contractRenewing:
		if contract.RenewsAt == nil {
			return texts.renewing
		}
		return at(texts.renews, contract.RenewsAt)
	case contractEnding:
		return at(texts.ending, contract.EndsAt)
	case contractCancelled:
		return cancelledText(texts, contract, at(texts.cancelled, contract.EndsAt))
	case contractGooglePlay:
		return texts.googlePlay
	case contractFailed:
		return texts.failed
	}
	return texts.manualReview
}

func cancelledText(texts cancellationTexts, contract Contract, text string) string {
	if contract.CanResume {
		return text + ". " + texts.resumable
	}
	return text
}

func providerName(slug string) string {
	switch strings.ToLower(slug) {
	case "", "lemonsqueezy":
		return "Lemon Squeezy"
	case "stripe":
		return "Stripe"
	case "paypal":
		return "PayPal"
	case googlePlayProvider:
		return "Google Play"
	}
	return slug
}

var staffReasonTexts = map[string]string{
	reasonRequestedDate:    "a specific end date later than the current period end was requested",
	reasonSuspended:        "past due, paused, unpaid or in an unexpected state",
	reasonNotListed:        "Payments no longer lists this subscription",
	reasonCancelRejected:   "Payments refused the cancellation (HTTP 400)",
	reasonRetriesExhausted: "automatic processing kept failing until the retries ran out",
	reasonNotSelected:      "not selected by the address owner or not named in the declaration",
	reasonEnded:            "ended before it was processed",
	reasonGooglePlay:       "Google Play subscription: cancel it in the Play Console",
	reasonResumed:          "was already cancelled when the request arrived but renews again; not selectable, so not cancelled automatically",
	reasonCancelRequested:  "Payments accepted the cancellation, the end date was not confirmed",
}

// staffEmail builds an English staff mail; the customer's name, address and
// declaration are in the staff copy of the receipt for the same reference.
func staffEmail(action *LegalAction, subject, messageSuffix string, lines ...string) cancellationEmail {
	header := append(staffDeclarationLines(action),
		"At submission, Coflnet did not verify the submitter's identity or control of the contact address.",
		submittedLegalText("Contract identifier provided through the form", action.ContractIdentifier))
	if action.Scope != "" {
		header = append(header, submittedLegalText("Part of the contract specified through the form", action.Scope))
	}
	return cancellationEmail{
		Subject:   fmt.Sprintf("Coflnet legal action %s: %s", action.Reference, subject),
		MessageID: action.Reference + messageSuffix,
		Body:      strings.Join(append(header, lines...), "\n"),
		ReplyTo:   action.Email,
	}
}

func staffDeclarationLines(action *LegalAction) []string {
	if isWithdrawal(action) {
		return []string{"Withdrawal processing for " + action.Reference}
	}
	return []string{
		"Cancellation processing for " + action.Reference,
		"Termination type: " + action.TerminationType,
		"Requested end: " + action.RequestedEnd,
	}
}

// legacyBazaarProGap is never searched: those subscriptions are billed by
// BazaarPro's own Stripe account, not through Payments.
const legacyBazaarProGap = "legacy BazaarPro subscriptions billed by BazaarPro's own Stripe account"

func notFoundStaffEmail(action *LegalAction, job LegalCancellationJob, coverage lookupCoverage) cancellationEmail {
	notSearched := append([]string{legacyBazaarProGap}, coverage.NotSearched...)
	return staffEmail(action, "no active contract found", "-cancellation-staff",
		"Status: "+job.Status, "",
		"No active subscription was found for the address. Searched: "+strings.Join(coverage.Searched, "; ")+". "+
			"The customer was asked to contact "+supportEmail+" with more information. "+
			"Not searched automatically: "+strings.Join(notSearched, "; ")+". "+
			"Check BazaarPro if the declarant mentions BazaarPro.")
}

func lookupFailedStaffEmail(action *LegalAction, job LegalCancellationJob) cancellationEmail {
	result, _ := decodeResult(job.Result)
	return staffEmail(action, "contract lookup failed, process manually", "-cancellation-staff",
		"Status: "+job.Status, "Last error: "+result.LastError, "",
		"ACTION REQUIRED: the contracts could not be looked up automatically. Process the declaration manually. "+
			"The customer has received the receipt only.")
}

// awaitingStaffEmail is sent just before the confirmation mail; fallbackAt
// is when the staff fallback goes out if that mail is sent now.
func awaitingStaffEmail(action *LegalAction, job LegalCancellationJob, contracts []Contract, fallbackAt time.Time) cancellationEmail {
	lines := append([]string{"Status: " + job.Status, "Contracts found:"}, staffContractLines(contracts)...)
	return staffEmail(action, "cancellation awaiting confirmation", "-cancellation-staff", append(lines, "",
		"The address owner was sent a confirmation link (valid until "+utcText(job.TokenExpiresAt)+"). "+
			"Nothing is cancelled until they confirm or a later check finds that the declaration names a payment or subscription ID of the contract. If it is neither confirmed nor rejected by about "+utcText(&fallbackAt)+
			", you get a mail to process the declaration manually.")...)
}

func fallbackStaffEmail(action *LegalAction, job LegalCancellationJob, contracts []Contract) cancellationEmail {
	lines := append([]string{"Status: " + job.Status, "Contracts found:"}, staffContractLines(contracts)...)
	return staffEmail(action, "unconfirmed cancellation, process manually", "-cancellation-unconfirmed", append(lines, "",
		"ACTION REQUIRED: the address owner has not confirmed this cancellation. The declaration took effect on receipt: "+
			"process it manually and send the customer the end dates.",
		"Before you cancel, compare the declarant's name and contract text (staff copy of the receipt) with the contract.",
		"CAUTION: the declarant's identity and control of the email address are NOT verified; anyone can submit any address. "+
			"The address owner can still answer \"I did not submit this cancellation\" with the link, which stays valid until "+utcText(job.TokenExpiresAt)+". "+
			"Before you act, re-check the job status: if it is rejected, do not cancel; if it is confirmed, the service "+
			"cancels the selected contracts at period end itself and you get the result mail.")...)
}

func rejectedStaffEmail(action *LegalAction, job LegalCancellationJob) cancellationEmail {
	contracts, _ := decodeContracts(job.Contracts)
	lines := append([]string{"Status: " + job.Status, "Contracts found:"}, staffContractLines(contracts)...)
	return staffEmail(action, "address owner says they did not submit this declaration", "-cancellation-rejected", append(lines, "",
		"ACTION REQUIRED: the owner of the email address used the confirmation link to state that they did not submit this cancellation. "+
			"Nothing was cancelled automatically and the customer gets no further mail. The declaration stays on file: review it.")...)
}

func resultStaffEmail(action *LegalAction, job LegalCancellationJob, result cancellationResult) cancellationEmail {
	lines := []string{"Status: " + job.Status}
	if result.LastError != "" {
		lines = append(lines, "Last error: "+result.LastError)
	}
	lines = append(append(lines, "Contracts:"), staffContractLines(result.Contracts)...)
	lines = append(lines, "", resultStaffInstruction(action, job, result))
	return staffEmail(action, "cancellation "+job.Status, "-cancellation-result-staff", lines...)
}

func resultStaffInstruction(action *LegalAction, job LegalCancellationJob, result cancellationResult) string {
	instruction := "The address owner confirmed; the customer is being sent the result above."
	switch {
	case job.DecidedAt != nil:
	case job.Selected != "":
		instruction = "Processed without the confirmation link because the declaration named a payment or subscription ID of the contract; the customer is being sent the result above."
	default:
		instruction = "No contract could be cancelled automatically (already ending or Google Play); the customer is being sent the status above without a confirmation link."
	}
	if hasState(result.Contracts, contractGooglePlay) {
		instruction += " ACTION REQUIRED: cancel the subscriptions marked googleplay in the Google Play Console; the customer is being told that we take care of it."
	}
	if hasState(result.Contracts, contractManualReview) || hasState(result.Contracts, contractFailed) {
		instruction += " ACTION REQUIRED: process the contracts marked manual_review or failed (not those marked not selected); the customer is being told that staff handle them."
	}
	if action.TerminationType != "extraordinary" {
		return instruction
	}
	return instruction + " ACTION REQUIRED: the customer declared an extraordinary termination; anything cancelled ends only at the end of the billing period. Review the request for extraordinary termination."
}

// withdrawalRefundDays is the refund deadline after receipt (section 357 BGB).
const withdrawalRefundDays = 14

// withdrawalRefundDeadline is the last day for a refund, in German time.
func withdrawalRefundDeadline(action *LegalAction) string {
	received := action.ReceivedAt.In(zoneForCheckout("DE", "").location)
	return received.AddDate(0, 0, withdrawalRefundDays).Format("2006-01-02")
}

// withdrawalStaffEmail is the one staff mail of a withdrawal, whatever its
// outcome: only staff can decide on the withdrawal and refund it.
func withdrawalStaffEmail(action *LegalAction, job LegalCancellationJob, result cancellationResult, coverage lookupCoverage) cancellationEmail {
	deadline := withdrawalRefundDeadline(action)
	lines := []string{"Status: " + job.Status}
	if result.LastError != "" {
		lines = append(lines, "Last error: "+result.LastError)
	}
	lines = append(lines, withdrawalContractLines(job, result)...)
	notSearched := append([]string{legacyBazaarProGap}, coverage.NotSearched...)
	return staffEmail(action, "ACTION REQUIRED: withdrawal, refund deadline "+deadline, "-withdrawal-staff", append(lines, "",
		withdrawalRenewalText(result),
		"ACTION REQUIRED: process the withdrawal by "+deadline+" (14 days after receipt). Check whether a right of withdrawal exists "+
			"and whether compensation for the use so far is due. Nothing is refunded automatically.",
		"Payments' refund endpoint only accepts invoices up to 3 days old; make later refunds in the payment provider's dashboard.",
		"Only subscriptions of the contact address were searched, not one-off purchases. Not searched automatically: "+
			strings.Join(notSearched, "; ")+".")...)
}

func withdrawalContractLines(job LegalCancellationJob, result cancellationResult) []string {
	if job.Status == withdrawalPrefix+jobStale || job.Status == withdrawalPrefix+jobLookupFailed {
		return []string{"Contracts found: not looked up"}
	}
	if len(result.Contracts) == 0 {
		return []string{"Contracts found: none"}
	}
	return append([]string{"Contracts found:"}, staffContractLines(result.Contracts)...)
}

func withdrawalRenewalText(result cancellationResult) string {
	if hasState(result.Contracts, contractCancelled) {
		return "Renewal: STOPPED for the contract marked cancelled, because the declaration named a payment or subscription ID of it. " +
			"The customer is being told so, and that staff process the withdrawal itself."
	}
	return "Renewal: NOT confirmed as stopped by the service. Check the contracts and stop the renewal yourself if the withdrawal concerns one. " +
		"The customer was sent nothing except the receipt, which may still be pending."
}

// withdrawalCustomerEmail tells the customer only that the renewal was
// stopped: whether the withdrawal is valid is for staff to decide.
func withdrawalCustomerEmail(action *LegalAction, result cancellationResult) cancellationEmail {
	texts := textsFor(action.Language)
	var labels []string
	for _, contract := range result.Contracts {
		if contract.State == contractCancelled {
			labels = append(labels, "- "+contractLabel(texts, contract))
		}
	}
	return customerEmail(action, fmt.Sprintf(texts.withdrawalSubject, action.Reference), "-withdrawal-result",
		fmt.Sprintf(texts.withdrawalStopped, action.Reference)+"\n"+strings.Join(labels, "\n"),
		texts.withdrawalNext,
	)
}

// staffContractLines lists everything staff need to act on a contract.
func staffContractLines(contracts []Contract) []string {
	lines := make([]string, 0, len(contracts))
	for _, contract := range contracts {
		line := fmt.Sprintf("- %s %s: service %s, provider %s, product %q, plan %s, subscription %s, Payments user %s (%s), status %s, renews %s, ends %s, resumable %t, checkout %s/%s",
			contract.ID, contract.State, contract.Service, providerName(contract.Provider), contract.Product, contract.PlanID,
			contract.ExternalID, contract.Account, contract.Source, contract.Status, utcText(contract.RenewsAt),
			utcText(contract.EndsAt), contract.CanResume, contract.Country, contract.Region)
		if foundViaBazaarProLogin(contract.AccountKind) {
			line += ", found via the BazaarPro login email (unverified at signup)"
		}
		if contract.Reason != "" {
			line += ", " + staffReasonTexts[contract.Reason]
		}
		lines = append(lines, line)
	}
	return lines
}

func utcText(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}
