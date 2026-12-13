package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

const (
	upstreamTimeout       = 10 * time.Second
	upstreamResponseLimit = 1 << 20
)

var (
	// errUserNotFound means the indexer has no account for the address.
	errUserNotFound = errors.New("user not found")
	// errCancelRejected means Payments refused the cancellation (400): retrying
	// the same request cannot succeed, so staff must take over.
	errCancelRejected = errors.New("cancellation rejected")
	// errResponseTooLarge is returned while reading a body past the cap.
	errResponseTooLarge = errors.New("upstream response too large")
	// errSubscriptionBusy means Payments holds the subscription's change lease
	// for another request; retrying shortly succeeds.
	errSubscriptionBusy = errors.New("subscription busy")
)

// upstreamStatusError is an unexpected HTTP status. Its text names only the
// service and the status, never the request URL (which contains the email).
type upstreamStatusError struct {
	service string
	status  int
}

func (e *upstreamStatusError) Error() string {
	return fmt.Sprintf("%s answered HTTP %d", e.service, e.status)
}

func newUpstreamHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   upstreamTimeout,
		Transport: &cappedTransport{base: http.DefaultTransport, limit: upstreamResponseLimit},
	}
}

func valueOf(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// cappedTransport limits every response body to limit bytes; reading past
// it fails, so a misbehaving upstream cannot exhaust memory.
type cappedTransport struct {
	base  http.RoundTripper
	limit int64
}

func (t *cappedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	response.Body = &cappedBody{body: response.Body, remaining: t.limit}
	return response, nil
}

type cappedBody struct {
	body      io.ReadCloser
	remaining int64
}

func (b *cappedBody) Read(buffer []byte) (int, error) {
	if b.remaining < 0 {
		return 0, errResponseTooLarge
	}
	if int64(len(buffer)) > b.remaining+1 {
		buffer = buffer[:b.remaining+1]
	}
	read, err := b.body.Read(buffer)
	b.remaining -= int64(read)
	if b.remaining < 0 {
		return 0, errResponseTooLarge
	}
	return read, err
}

func (b *cappedBody) Close() error {
	return b.body.Close()
}

// upstreamErrorKind classifies an error for logs without its text, which can
// contain the request URL and therefore the submitter's email address.
func upstreamErrorKind(err error) []any {
	var statusErr *upstreamStatusError
	if errors.As(err, &statusErr) {
		return []any{"service", statusErr.service, "status", strconv.Itoa(statusErr.status)}
	}
	switch {
	case errors.Is(err, errResponseTooLarge):
		return []any{"kind", "response_too_large"}
	case errors.Is(err, errBazaarProResponse):
		return []any{"kind", "bazaarpro_contract"}
	case errors.Is(err, context.DeadlineExceeded) || isTimeout(err):
		return []any{"kind", "timeout"}
	case errors.Is(err, errCancellationUnconfirmed):
		return []any{"kind", "cancellation_unconfirmed"}
	case errors.Is(err, errSubscriptionBusy):
		return []any{"kind", "subscription_busy"}
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return []any{"kind", "connection"}
	}
	return []any{"kind", "other"}
}

// describeUpstreamError explains an error for the staff mail in fixed words,
// never with the error text (it can contain the email address).
func describeUpstreamError(err error) string {
	var statusErr *upstreamStatusError
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errCancellationUnconfirmed):
		return "Payments accepted a cancellation but did not report the subscription as ending afterwards"
	case errors.Is(err, errSubscriptionBusy):
		return "Payments reported the subscription as busy with another change"
	case errors.Is(err, errCancelRejected):
		return "Payments refused the cancellation (HTTP 400)"
	case errors.Is(err, errResponseTooLarge):
		return "an upstream response exceeded 1 MiB"
	case errors.Is(err, errBazaarProResponse):
		return "the BazaarPro internal API answered outside its contract"
	case errors.As(err, &statusErr):
		return fmt.Sprintf("%s answered HTTP %d", statusErr.service, statusErr.status)
	case errors.Is(err, context.DeadlineExceeded) || isTimeout(err):
		return "an upstream call timed out"
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return "an upstream service was unreachable"
	}
	return "an unexpected upstream error"
}

func isTimeout(err error) bool {
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}
