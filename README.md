# feedback

## env vars

### DB_HOST

### DB_PORT

### DB_USER

### DB_PASSWORD

### DB_NAME

### WEBHOOK_URL
Discord webhook the feedback endpoint forwards to.

## Error reports and Discord delivery

Submit `feedbackName: "web-error"` with a JSON-encoded `feedback` object containing
`reportId` and `error.message`. A human-written `additionalInformation` comment is
optional for these reports. `FeedbackName` and the legacy typo `fedbackName` are
also accepted. Ordinary feedback keeps its existing comment requirements.

Error reports appear in Discord as a short summary with the report ID, database
ID, URL, timestamp, error message, trace ID and Next.js digest when provided.
Download **feedback.json** for the complete original report, including
`error.stack`, nested `error.cause` stacks, `errorLog` and browser metadata.
Only the message preview is shortened. Other feedback exceeding Discord's
2,000-character content limit uses the same attachment mechanism. Mentions are
disabled, and `wait=true` requests confirmation that Discord saved the message.

The full report is stored in `feedbacks.feedback` before the webhook is called.
Search `feedback.discord.delivery.attempt` / `.completed` logs by `reportId`;
failed delivery logs include the database `feedbackId` and Discord's bounded
error response body. Recover a stored report using its report reference:

```sql
SELECT id, created_at, feedback
FROM feedbacks
WHERE feedback LIKE '%<reportId>%'
ORDER BY created_at;
```

Discord failures return `502` so the client can retry. Duplicate storage detection
does not suppress another delivery attempt. Repeated submissions can therefore
produce duplicate Discord messages; use `reportId` to recognize the same report.
This endpoint has no background delivery worker: automatic delivery after a crash
or an abandoned retry would require a durable Discord outbox, as used for the
separate email flows. Stored reports remain available for manual lookup.

Deploy this service update before the frontend's comment-free error-report button.
For server errors, use `error.digest` plus timestamp/path to find the frontend's
`web.request.error` log, then follow its trace ID if present. Browser reports cannot
recover server stacks hidden by Next.js. Minified browser frames require source
maps from the matching frontend build to resolve original source locations.

## feedback limits

The three feedback endpoints reject bodies over 1 MiB (`413`) and more than
30 requests per minute from one client (`429`), counted per replica in
`feedback_rejected_total{reason="body_too_large"|"rate_limited"}`. The client
is identified like for the confirmation endpoints below.

## contact form (landing page)

`POST /api/contact-form` receives the landing page contact form and delivers it
to staff by email over the service's existing SMTP configuration (the same
one used for legal-action receipts). The submission is first written to a
CockroachDB outbox so delivery survives restarts; a background worker then
sends it and retries transient SMTP failures with backoff. The outbox row is
deleted as soon as the email is sent, so the submitted name/email/message are
retained only for as long as delivery is pending. The email's `Reply-To` is
set to the submitter's own address so staff can answer directly, and its
subject is `Contact form: <first words of the message>`. The endpoint returns
`500` without queuing if SMTP or the destination inbox is not configured, or
if the durable write fails. The sender name is optional; email and message are
required so staff can answer.

Contact-form messages previously went to a private Discord channel via a
dedicated webhook, with a 96-hour deletion job for each posted message. That
path has been removed: Discord webhooks could not reliably guarantee the
promised deletion in production, so delivery moved to email, whose outbox row
is deleted immediately after a successful send instead of on a delay.

The form is protected by several anti-spam layers:

1. **Honeypot** – a hidden `website` field; any value is dropped.
2. **Proof-of-work challenge** – the browser must `GET /api/contact-form/challenge`
   and solve `sha256(challenge + nonce)` with `CONTACT_POW_DIFFICULTY` leading
   hex zeros before it may submit. Signed with an HMAC so it can't be forged.
3. **Timing + replay** – challenges must be a few seconds old, expire after 20
   minutes and can be used only once.
4. **Content blacklist / scoring** – known spam domains (link shorteners,
   telegra.ph, …), crypto/gambling/SEO/job-scam phrases, link heuristics and
   foreign-language "what's your price" pings are rejected.

The honeypot and content blacklist (layers a human never trips) drop the
message silently with `200` so bots can't tell they were caught. Protocol
failures (invalid/expired/replayed challenge, bad proof-of-work, malformed
fields) return `400` so a real client retries instead of showing a false
success. The browser fetches and solves the challenge as soon as the user
starts filling the form and waits out the min-fill window locally, so a
legitimate submit is never rejected for timing.

### CONTACT_INBOX

Mailbox contact-form submissions are delivered to. Falls back to
`LEGAL_ACTION_INBOX` when unset; if set, it must be a valid address or the
contact form fails closed rather than silently falling back. Contact-form
delivery also requires `SMTP_DPA_VERIFIED` and the rest of the `SMTP_*`
settings documented under [legal contract actions](#legal-contract-actions)
below, since it reuses that same SMTP configuration.

### CONTACT_POW_DIFFICULTY
Number of leading hex zeros required in the proof-of-work (default `4`, max `8`).

### CONTACT_CHALLENGE_SECRET
HMAC secret for signing challenges. If unset, an ephemeral random secret is
generated at startup (challenges won't survive a restart). Replay state is stored
in CockroachDB with a unique key shared by both forms, so used challenges remain
rejected across restarts and replicas. Configure the same secret on every replica
so challenges can be verified by any instance. Only the random challenge and
expiry are stored; expired keys are periodically deleted.
Both forms return `503` without accepting data if replay storage is unavailable.

Contact submissions are limited to 200 characters for the optional name and
10,000 characters for the message. All routes reject requests with a
`Content-Encoding` header (`415`), because decompression is not size-limited.
Both forms reject bodies over 128 KiB, invalid
UTF-8 and NUL in persisted fields, and malformed email addresses. SQL queries
use bound parameters; SQL-like text is kept as data, and receipts are plain text.

### CONTACT_BLOCKLIST
Optional comma-separated extra keywords to reject, applied without a redeploy.

## legal contract actions

`POST /api/legal-action` is a separate acceptance path for withdrawal and
cancellation declarations. It reuses the signed proof-of-work challenge, but
never applies the contact-form honeypot or spam blacklist. A `201` response is
returned only after the complete declaration, server-generated reference and
server receipt time have been committed to CockroachDB together with its email
delivery state. The JSON response immediately contains the same reference and
a complete durable text receipt. A background worker sends that exact persisted
receipt in two independent SMTP transactions. The staff copy goes first and only
to the configured legal inbox, with the requester as `Reply-To`, so a refused or
mistyped requester address can never keep staff from seeing the declaration.
The requester receipt goes to the requester only, with the legal inbox as
`Reply-To`. A staff copy that was delivered is recorded and not resent when
the requester receipt is retried. Delivery is at least once: if recording the
staff copy keeps failing while the receipt keeps failing, the staff copy is
resent on each retry (bounded by the backoff). Failed deliveries are retried
with backoff, counted in `legal_delivery_failures_total{copy="staff"|"receipt"}`
(not paging) and logged with `outbox_id`, `copy`, `attempt` and either the SMTP
reply code (`smtp_code`) or a fixed `kind` (`connection` or `other`), never
addresses, names or error text. The gauge
`legal_delivery_oldest_pending_seconds{copy="staff"|"receipt"}` is the age of
the oldest undelivered staff copy or receipt (0 when none), updated every
minute whether or not SMTP is configured; alert on it to detect stuck jobs.
The outbox stores only a foreign-key reference to the legal-action record, not a
second copy of its personal data.

Mails are sent in the order they are due, up to 50 per worker every 5 seconds.
Each failed attempt puts a retry 10 minutes further back (at most 60), so new
mails go first but cannot starve retries. An
address gets at most 5 receipts in 24 hours (case and a `+tag` are ignored);
further receipts are postponed with backoff until the window allows them. The
staff copy is never held back and no declaration is refused. Automatic
cancellation waits for the receipt unless the declaration names a payment ID of
the contract, so it is delayed too. Postponed receipts
count towards the oldest-pending gauge of `copy="receipt"`.

Every request must include a client-generated UUID v4 in `submissionId`.
If the client loses the response, it retries the same declaration and
`submissionId` with a fresh proof-of-work challenge. The unique database key
then returns the original reference, timestamp and receipt without creating
another declaration or outbox job. Reusing the ID for different content
returns `409`.

For withdrawal, name, contract identification and the receipt email channel are
required under § 356a(2)–(3) BGB. Cancellation requires the same fields so the
requester and contract are unambiguous and the confirmation can be transmitted
as required by § 312k(2)–(4) BGB. The email address must be valid. Cancellation
`terminationType` defaults to
`ordinary`; `requestedEnd` defaults to the earliest possible date and, when
supplied, is normalized to that choice or an ISO date. The
extraordinary-termination reason is also optional. Supplied structured values
are persisted and reproduced in the server and email receipts.

The endpoint fails closed with `503` before accepting a declaration when
durable storage or the retention setting is unavailable. SMTP and the legal
mailbox are delivery channels, not acceptance prerequisites: if either is
temporarily unavailable, the declaration is still accepted and its
transactional delivery job stays queued until the service restarts with valid
configuration. Port `465` uses implicit TLS; all other ports must advertise
STARTTLS. TLS 1.2 or newer is required.

### SMTP_DPA_VERIFIED

Must equal `true`. Set this attestation only after the selected mail
provider's recipient entity, DPA or other applicable role terms, processing
region and international-transfer safeguard have been verified and
documented.

### SMTP_HOST

SMTP server hostname.

### SMTP_PORT

SMTP server port.

### SMTP_USER

SMTP authentication user.

### SMTP_PASSWORD

SMTP authentication password. Leave empty to connect without SMTP authentication.

### SMTP_FROM

Receipt sender, either an email address or a mailbox such as
`Coflnet Legal <legal@example.com>`.

### LEGAL_ACTION_INBOX

Required legal mailbox for operational review and processing of every accepted
withdrawal or cancellation. It must be a valid address whose access is limited
to authorized personnel. It receives its own copy of every receipt (staff
copy, separate SMTP transaction) and is the `Reply-To` of the requester receipt.
The requester receipt no longer copies it.

### LEGAL_ACTION_RETENTION_YEARS

Defaults to `6`, the number of full calendar years after the receipt year for
received and sent commercial letters under § 257 HGB. If set, it must equal
`6`; another value disables acceptance rather than silently changing the
documented retention period. Each accepted record receives an indexed expiry
at the start of the following year. A daily job deletes expired records only
after both the staff copy and the requester receipt were delivered and while no
legal hold is set.

### automatic cancellation processing

Many cancellation declarations come from people without a contract. Every
accepted declaration therefore also gets a durable
`legal_cancellation_jobs` row, created in the same transaction as the
declaration and its receipt outbox row. A background worker processes it once
the staff copy of the declaration was delivered. A cancellation that names no
payment ID of the contract also waits for the customer receipt, so the receipt
arrives before every other mail; its delivery makes the job due at once and
restarts its attempts. With a payment ID, a refused or postponed receipt does
not delay the cancellation, and the result mail can arrive first. Leasing and
backoff work like the receipt outbox.

Nobody verifies that the submitter controls the email address, so an address
alone never cancels anything. The service looks the contracts up and cancels
only with one of two proofs: the declaration names a payment or subscription
ID of the contract (see "payment ID" below), or the address owner confirms
through an emailed link. Staff processing of the declaration stays the
baseline; the link is a shortcut. The declaration is effective on receipt
either way, and the mails say so.

0. **Stale declarations.** A job first picked up more than 7 days after the
   declaration was received (e.g. the feature was off or broken meanwhile)
   is not looked up and the customer gets no mail: it ends as `stale`
   (logged with the job id, counted in the `stale` outcome) and staff
   process the declaration from its staff copy, as before this feature.
1. **Lookup.** The contract sources are asked for the submitted address
   (see below). Expired, ended and never completed (`pending`) subscriptions
   do not count. Any upstream error is retried (8 attempts, about two hours,
   counted from the delivery of a cancellation's receipt), then staff get a `lookup_failed` mail; an error never produces a "not
   found" mail.
   - Nothing active: the customer is told that no active subscription was
     found for the address *in our systems* and asked to contact
     support@coflnet.com with more information; staff get a copy.
   - Only contracts nobody can cancel here (already ending, Google Play): the
     customer gets their status without a link; staff get a copy. Google
     Play contracts make the job `manual_review`: staff cancel them in the
     Google Play Console (ACTION REQUIRED in the staff mail), and the
     customer is told "we will take care of it; you can also cancel it
     yourself in Google Play: <link>".
   - Otherwise: a confirmation token is created (32 random bytes, base64url;
     only its SHA-256 hash is stored, valid 30 days) and the customer gets the
     **confirmation mail** (en/de by form language) listing the contracts with
     their renewal or end dates and the link
     `https://coflnet.com/cancel-contract/confirm#t=<token>`
     (`/de/cancel-contract/confirm` in German). The token is in the URL
     fragment, so it never reaches server logs or referrers. Staff get a copy
     listing the contracts. If the confirmation mail fails, the retry replaces
     the token (only its hash is kept) and the mail gets a new Message-ID.
     Known risk (accepted): if the mail went out but recording that failed,
     the retry also replaces the token, so the first mail's link answers 404
     and the owner has to use the second mail.
   - **Payment ID.** The link is skipped when the contract text names an ID
     that Payments confirms for the contract: its subscription ID, or one of
     its payments (`GET /api/Subscription/{id}/invoices`, e.g. the PayPal
     transaction ID in the purchase confirmation). Only words of at least 12
     characters with a letter and a digit count; numeric IDs (Lemon Squeezy)
     are sequential and can be guessed. The contract must be renewing and the
     only selectable one, else the link is sent. A check that fails upstream is
     retried up to the job's fourth attempt, then the link is sent; the check
     is repeated once, 10 minutes after every start, until the staff fallback
     is due. A match cancels like a confirmation (step 3), but only the named
     contract is processed, and `decided_at` stays empty.
2. **Staff fallback.** If the owner neither confirms nor rejects by
   `max(confirmation mail sent + 12 h, min(lookup + 72 h, earliest renewal of
   a cancellable contract − 24 h))`, staff get "unconfirmed cancellation,
   process manually"; the owner always gets at least 12 hours to answer. The
   time is stored together with the token when the confirmation mail is
   sent. The job status is re-read right before the fallback mail, so a
   decision that arrived meanwhile suppresses it. The fallback mail warns
   that the declarant's identity and control of the address are unverified,
   that the owner can still answer "I did not submit this cancellation"
   until the link expires, and that staff must re-check the job status
   before acting. The link stays
   usable until it expires; a later confirmation is still executed
   (cancelling an already ending subscription changes nothing). When the
   link expires unused, the job ends (`expired`).
3. **Confirm** (page → `POST /api/legal-action/cancellation/confirm`) with
   the selected contracts wakes the worker. Ownership is now proven, so every
   selected contract is cancelled at the end of its period
   (`DELETE /api/Subscription/cancel/{externalId}?userId=<account>`),
   including PayPal, whose cancellations cannot be resumed. The end date is
   read back from Payments. Per contract:
   - Google Play cannot be cancelled by us (and is not selectable): the job
     becomes `manual_review`, staff cancel it in the Google Play Console, and
     the customer is told that we take care of it and that they can also
     cancel it themselves at
     https://play.google.com/store/account/subscriptions.
   - Selectable contracts the owner left unchecked are not cancelled, do not
     need staff and are listed as "not selected by you, the contract
     continues" (`notSelected: true` in the view).
   - A contract that ended between lookup and confirmation is listed as
     "the contract has already ended", never as cancelled.
   - `past_due`, paused, unpaid or unknown status, or no longer listed:
     staff (`manual_review`). Payments confirms Stripe cancellations only for
     active/trialing subscriptions.
   - A requested end date later than the contract's current period end (as a
     date in the customer's zone): staff. An earlier date or "earliest
     possible": cancelled at period end, the earliest possible date.
   - Payments refuses the cancel (HTTP 400): that contract `failed`, staff
     take over; the others continue. Payments' `SubscriptionBusyException`
     shares HTTP 400 and is recognised by its message and retried; a
     dedicated slug or 409 in Payments would be sturdier.
   - Transient errors and a cancel whose end date does not show up yet are
     retried with the progress kept (a contract already cancelled is never
     cancelled again); after 8 attempts the rest fail to staff. A contract
     is stored as `cancel_requested` before the cancel call (no call without
     it), so a cancel whose response was lost (timeout, crash) is reported as
     cancelled by us on the retry rather than as already ending.
   An `extraordinary` termination is cancelled at period end and both mails
   say that staff review the request for extraordinary termination.
   The **result mail** goes to the customer (each contract's end date) and to
   staff; job status `done`, `manual_review` or `failed`.
4. **Reject** ("I did not submit this", `POST .../reject`): staff get
   "address owner says they did not submit this declaration"; nothing is
   cancelled, the customer gets no further mail, the declaration stays on
   file.

**Withdrawals** use the same lookup and the same payment ID rule, but only to
stop the renewal; a withdrawal limited to part of a contract never does. They
never get a confirmation link or a "not found" mail. Staff always get one
ACTION REQUIRED mail with the contracts found and the refund deadline (14 days
after receipt): whether the right of withdrawal exists, compensation for use
and the refund itself are theirs to decide, and one-off purchases are not
searched. The customer gets a mail besides the receipt only when a renewal was
stopped; it does not say that the withdrawal is valid. Without a payment ID
the job ends as `manual_review`, with the error in the staff mail if the check
kept failing. A withdrawal never waits for the customer's receipt.

Withdrawals are queued as `withdrawal_pending`. Versions that only know
cancellations finish such a job without processing it. That protects only jobs
before their lookup: before a rollback to such a version, wait until
`SELECT count(*) FROM legal_cancellation_jobs j JOIN legal_actions a ON
a.reference = j.legal_action_reference WHERE a.action = 'withdrawal' AND
j.finished_at IS NULL AND j.status <> 'withdrawal_pending'` is 0, or it mails
those customers a cancellation result. Ten minutes after
every start and then hourly, withdrawals of the last 7 days without a job, or
with one finished that way, are queued as `withdrawal_review`: staff may have
settled them already, so staff get the mail with the contracts, but no payment
ID is checked and nothing is cancelled.

Dates in customer mails are shown in each contract's customer zone: Payments'
`checkoutCountry`/`checkoutRegion` of the subscription map to an IANA zone
(`timezone.go`: countries with a single zone from tzdata `zone.tab`, generated
into `timezones_gen.go` by `tools/tzgen/generate.sh` from a pinned, checksummed
tzdata release; a US state table; a few multi-zone countries where one zone
covers practically everyone). Without a known zone (Lemon Squeezy has no
country, most multi-zone countries) dates are in UTC. The zone is always
named, plus the UTC time: `9 January 2027, 12:30 (America/New_York) (17:30
UTC)`. The receipt time uses the contracts' common zone, else UTC. Staff mails
use UTC. The zone database is embedded in the binary (`time/tzdata`).
Payments `GET /User/{userId}` (IP address, ZIP code) is never called.

Mails (all recorded separately, rendered from stored state so retries resend
identical text):

| mail | to | Message-ID |
| --- | --- | --- |
| lookup notice (contracts found / not found / lookup failed) | staff | `<ref>-cancellation-staff` |
| not found | customer | `<ref>-cancellation` |
| confirmation link | customer | `<ref>-cancellation-confirm-<hash prefix>` |
| unconfirmed, process manually | staff | `<ref>-cancellation-unconfirmed` |
| result | staff | `<ref>-cancellation-result-staff` |
| result | customer | `<ref>-cancellation-result` |
| owner rejected | staff | `<ref>-cancellation-rejected` |
| withdrawal, action required | staff | `<ref>-withdrawal-staff` |
| withdrawal, renewal stopped | customer | `<ref>-withdrawal-result` |

Staff mails are English, go to the legal inbox with Reply-To the customer and
list each contract with service, provider, product, plan, subscription id,
Payments account, status, dates and checkout country. Contracts found via a
BazaarPro login email are marked "found via the BazaarPro login email
(unverified at signup)". Customer mails are
en/de with Reply-To support@coflnet.com; each delivered customer mail extends
the declaration's retention like the receipt.

Metrics: `legal_cancellation_outcomes_total{outcome}` counts jobs entering a
status (`not_found`, `lookup_failed`, `awaiting_confirmation`, `confirmed`,
`rejected`, `expired`, `done`, `manual_review`, `failed`, `stale`);
`legal_cancellation_failures_total{stage="upstream"|"staff_mail"|"customer_mail"}`;
`legal_cancellation_oldest_pending_seconds` is how long the longest-waiting
job has been waiting for the service (jobs waiting for the address owner count
only once their staff fallback is due; 0 when none; updated every minute even
while the feature is off). Logs carry the job id, attempt, status and an error
kind or HTTP status, never addresses, names, tokens or upstream bodies.

#### contract sources

A `ContractSource` finds, refreshes and cancels the contracts of an address
with one backend; `ContractSourcesFromEnv` (contractsource.go) is the
registry. Today there is one, `sky-payments` (`PAYMENTS_BASE_URL`), which
asks two account resolvers and merges their subscriptions. Repeated Payments
user ids are listed once (the first resolver's, i.e. the Coflnet account
found by its own email wins over the same account reached through
BazaarPro), and repeated external ids are dropped:

- **Coflnet account**: SkyIndexer `GET /User/{email}` gives the numeric
  account id. The answer is accepted only if the account's email equals the
  submitted one (case-insensitive), because that endpoint also matches
  numeric and Google ids. SkyIndexer has no error handler for its
  `user_not_found` exception, so a missing account is a 500 whose body
  contains `user_not_found`; only that counts as "no account". Subscriptions
  whose product slug starts with `l_bazaarpro` are labelled BazaarPro, the
  rest SkyCofl.
- **BazaarPro accounts** (`BAZAARPRO_INTERNAL_URL` set): BazaarPro-API's
  internal `POST /internal/v1/payment-accounts` `{"email":...}` returns the
  Payments user ids of every BazaarPro user with that login email
  (case-insensitive): `kind: email` (the login email, or its MD5 hex as
  `normalizeUserId`) and `kind: coflnet` (the linked Coflnet account). Each
  is listed in Payments; `email` subscriptions are BazaarPro. Of a `coflnet`
  account only BazaarPro plans (slug prefix `l_bazaarpro`, as accounts.ts
  `isBazaarProProduct`) are taken: the BazaarPro login email is unverified,
  so it must not reach the account's SkyCofl contracts, which only the
  account's own email finds (Coflnet resolver above, whose full listing wins
  the dedupe). The email-as-id accounts (submitted spelling and lowercase)
  are listed too, because deleting a BazaarPro user does not cancel its
  Payments subscriptions and the endpoint then returns nothing. Only
  `200 {"accounts":[]}` means "no BazaarPro user"; every other answer (400, 401, 503, an unknown path's 404, a
  missing list, an unknown kind, a timeout) is an upstream error and the
  lookup is retried, never a "not found" mail, and never falls back to the
  email guess alone. A 401 is also logged as a credentials misconfiguration
  (without the token, at most once per 10 minutes).
- **BazaarPro email account** (fallback, only while `BAZAARPRO_INTERNAL_URL`
  is unset): BazaarPro books subscriptions on the login email as Payments
  user id (MD5 hex when longer than 32 UTF-16 units, as BazaarPro-API
  `normalizeUserId`). It stores emails as typed at signup, so the submitted
  spelling and its lowercase form are asked. Everything there is BazaarPro.

Gaps: legacy BazaarPro subscriptions billed by BazaarPro's own Stripe account
(`user.subscriptionId`) are not reachable. BazaarPro emails are not verified
at signup, so a BazaarPro account may hold subscriptions of someone who used
the address without owning it; staff mails mark every contract reached
through a BazaarPro login email (both kinds of the endpoint and the
fallback). In fallback mode, BazaarPro subscriptions booked on a linked
Coflnet account are only found when the submitted address is that Coflnet
account's email (a customer who logs into BazaarPro with one address but
pays through a Coflnet account with another is missed); configuring
`BAZAARPRO_INTERNAL_URL` closes this gap. The "not found" staff mail lists
what was searched and these gaps for the running configuration. This is why
the "not found" customer mail does not claim certainty and keeps the
support@coflnet.com hint.

Another Payments instance (ane/tab/dash payments) is one more
`newPaymentsContractSource` entry with its base URL and resolvers; a
non-Payments backend implements `ContractSource`. The flow does not change.
Every configured source must answer for a lookup to succeed.

#### confirmation endpoints

`POST /api/legal-action/cancellation/view`, `/confirm` and `/reject` (JSON,
see openapi.yaml) serve https://coflnet.com/cancel-contract/confirm. They use
the app's CORS (coflnet.com and www.coflnet.com are allowed), answer
`Cache-Control: no-store`, accept at most 4 KiB, and answer 404
`{"error":"not_found"}` for unknown, expired and malformed tokens alike.
Viewing works until the token expires, also after a decision; confirm and
reject are single use (409 `already_decided`). Responses contain no account
ids, emails or subscription ids. Requests are limited in memory per replica
(429 `rate_limited`): 60 per minute per token, and 600 per minute per client
for unknown, expired and malformed tokens. While a client's budget is used up,
its requests are refused without a database lookup; other clients are not
affected. The client is the `CF-Connecting-IP` header (the pod is only
reachable through a gateway fed by Cloudflare, which overwrites it), else the
peer address. The 256-bit tokens cannot be guessed, so the limits only protect
the database.

#### network scope

Feedback calls only SkyIndexer `GET /User/{email}`, Payments
`GET /api/Subscription/u/{userId}`,
`GET /api/Subscription/{subscriptionId}/invoices` and
`DELETE /api/Subscription/cancel/{subscriptionId}`, and (when configured)
BazaarPro-API `POST /internal/v1/payment-accounts`. The generated clients
(`clients/`) contain only these operations and fields; that is the
code-level restriction. Restricting paths at the network layer is not
possible today: Cilium L7 HTTP rules are blocked by a Kyverno guardrail.

### PAYMENTS_BASE_URL

Base URL of the Payments service, e.g.
`http://sky-payments.payment.svc.cluster.local:8000`.

### SKY_INDEXER_BASE_URL

Base URL of SkyIndexer, e.g. `http://sky-indexer.sky.svc.cluster.local:8000`.

### BAZAARPRO_INTERNAL_URL / BAZAARPRO_INTERNAL_TOKEN

Optional. Base URL of BazaarPro-API's internal listener, e.g.
`http://skyblock-bz-skyblock-bz-bazaarproapi-internal.skyblock-bz.svc.cluster.local:3002`.
When set, BazaarPro accounts are resolved through its internal endpoint
(see contract sources); when unset, the login email is guessed as Payments
user id and linked Coflnet accounts with another email are missed. A set but
invalid URL keeps automatic cancellation processing off (logged at startup).
`BAZAARPRO_INTERNAL_TOKEN` is sent as `Authorization: Bearer <token>` when
set; it must match BazaarPro-API's `INTERNAL_API_TOKEN`.

Automatic cancellation processing runs only when both URLs, SMTP and
`LEGAL_ACTION_INBOX` are configured. Otherwise the service logs that it is
off at startup and the jobs stay queued until it is enabled. Unfinished jobs
are not dropped, but the retention purge deletes a job together with its
expired declaration (at least six years after receipt).

### LEGAL_CONFIRM_BASE_URL

Origin of the confirmation page in the link, default `https://coflnet.com`.

### regenerating the Payments, SkyIndexer and BazaarPro clients

`clients/payments`, `clients/indexer` and `clients/bazaarpro` are generated with a pinned
oapi-codegen from the committed `openapi.subset.json` files, which contain
only the operations and fields used here. Run `clients/generate.sh` to
regenerate. To refresh the subsets, pass full swagger.json files:
`clients/generate.sh payments-swagger.json indexer-swagger.json`. The script
header describes how each service's CI produces them with the Swashbuckle CLI
(the Payments subset was taken from the deployed spec, the SkyIndexer subset
from a Release build of `origin/main`; `checkoutCountry`, `checkoutRegion`
and `product.slug` were added from the Payments models of `origin/main`).
`clients/bazaarpro/openapi.subset.yaml` is a copy of BazaarPro-API's
hand-written `docs/internal-api.openapi.yaml` (only Feedback's operation);
refresh it with `clients/generate.sh "" "" internal-api.openapi.yaml`.

### retention policy required before production

The configured period and backup-erasure schedule must remain documented in
the controller's retention register. Pending receipts and records under legal
hold are not automatically purged. The legal inbox must have an owned review
workflow and monitoring; delivery to that mailbox is the hand-off, not proof
that the requested contract action was completed (except for contracts the
result mail of automatic cancellation processing reports as cancelled).


## example

example post body

````
{
    "Feedback": "{\"key1\": \"value1\", \"key2\": \"value2\"}",
    "User": "user1",
    "Context": "project1",
    "FeedbackName": "feedbackForPurpose1"
}
````
