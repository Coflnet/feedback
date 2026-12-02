package main

import (
	"bytes"
	"compress/gzip"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strconv"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
)

func TestFormEmailValidation(t *testing.T) {
	for _, email := range []string{"jane@example.com", "dazaaiii0x+cofltest@gmail.com", "o'connor@example.com", "foo..bar@docomo.ne.jp", "foo.@docomo.ne.jp", ".foo@docomo.ne.jp", `"foo"@example.com`, "jürgen@müller.de"} {
		if !looksLikeEmail(email) {
			t.Errorf("valid mailbox rejected: %q", email)
		}
	}
	for _, email := range []string{"<jane@example.com>", "jane@example.com,bob", "jane@example.com\r\nBcc: victim@example.com", "jane\x00@example.com", "jane\xff@example.com", "jane@example.com>", "jane@example.com(comment)", strings.Repeat("a", 243) + "@example.com"} {
		if looksLikeEmail(email) {
			t.Errorf("malformed mailbox accepted: %q", email)
		}
	}
}

func TestContactRejectsMalformedOrOversizedFields(t *testing.T) {
	for _, test := range []struct{ field, value string }{
		{"name", strings.Repeat("a", 201)}, {"message", strings.Repeat("a", 10001)},
		{"name", "Jane\x00Doe"}, {"message", "hello\xffworld"},
		{"email", "jane@example.com>"}, {"email", "jane@example.com\r\nBcc: other@example.com"},
	} {
		t.Run(test.field+"/"+strconv.Itoa(len(test.value)), func(t *testing.T) {
			app, handler := newContactApp(t)
			form := validSolvedForm(t, app, "Jane", "jane@example.com", "A question about your service.")
			form.Set(test.field, test.value)
			if status := postForm(t, app, form); status != http.StatusBadRequest {
				t.Fatalf("got %d, want 400", status)
			}
			if len(handler.contactMailStore.(*memoryContactMailStore).queued) != 0 {
				t.Fatal("invalid data queued")
			}
		})
	}
}

func TestLegalRejectsMalformedTextAndMailbox(t *testing.T) {
	for _, field := range []string{"name", "email", "contract", "scope"} {
		t.Run(field, func(t *testing.T) {
			store := &memoryLegalActionStore{}
			app := newLegalActionApp(store)
			form := validLegalActionForm(t, app)
			form.Set(field, "value\x00@example.com")
			if status, _ := postLegalAction(t, app, form); status != http.StatusBadRequest {
				t.Fatalf("got %d, want 400", status)
			}
			if store.acceptCount != 0 {
				t.Fatal("invalid declaration accepted")
			}
		})
	}
}

func TestFormsRejectOversizedBodiesBeforeChallenge(t *testing.T) {
	app, handler := newContactApp(t)
	app.Post("/api/legal-action", handler.postLegalAction)
	for _, path := range []string{"/api/contact-form", "/api/legal-action"} {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("message="+strings.Repeat("a", formBodyLimit)))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			resp, err := app.Test(req, -1)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != fiber.StatusRequestEntityTooLarge {
				t.Fatalf("got %d, want 413", resp.StatusCode)
			}
		})
	}
}

func TestContactBoundaryLengthsAndLiteralPayload(t *testing.T) {
	app, handler := newContactApp(t)
	payload := "'; DROP TABLE legal_actions; -- <script>alert(1)</script>\n"
	message := payload + strings.Repeat("é", 10000-len([]rune(payload)))
	name := strings.Repeat("ö", 200)
	form := validSolvedForm(t, app, name, "o'connor@example.com", message)
	if status := postForm(t, app, form); status != http.StatusOK {
		t.Fatalf("got %d, want 200", status)
	}
	queued := handler.contactMailStore.(*memoryContactMailStore).queued
	if len(queued) != 1 || queued[0].Name != name || queued[0].Message != message {
		t.Fatal("valid text was not preserved")
	}
}

func gzipBody(t *testing.T, body []byte) []byte {
	t.Helper()
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return compressed.Bytes()
}

func TestAllRoutesRejectCompressedBodies(t *testing.T) {
	app, handler := newContactApp(t)
	api := &ApiHandler{}
	app.Post("/api/legal-action", handler.postLegalAction)
	app.Post("/api", api.feedbackPostRequest)
	// Not multipart: fasthttp parses that before the middleware runs.
	body := gzipBody(t, []byte("message="+strings.Repeat("a", formBodyLimit)))
	for _, path := range []string{"/api/contact-form", "/api/legal-action", "/api"} {
		// An empty or harmless first header must not hide the one Fiber decodes.
		for _, encodings := range [][]string{{"gzip"}, {"br"}, {"deflate"}, {"", "gzip"}, {"identity", "gzip"}} {
			t.Run(path+"/"+strings.Join(encodings, "+"), func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.Header["Content-Encoding"] = encodings
				resp, err := app.Test(req, -1)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				if resp.StatusCode != fiber.StatusUnsupportedMediaType {
					t.Fatalf("got %d, want 415", resp.StatusCode)
				}
			})
		}
	}
}

func TestLargestValidContactFormFitsBodyLimit(t *testing.T) {
	app, _ := newContactApp(t)
	// Emoji are the worst case: 12 URL-encoded bytes per character.
	form := validSolvedForm(t, app, strings.Repeat("😀", 200), "jane@example.com", strings.Repeat("😀", 10000))
	if status := postForm(t, app, form); status != http.StatusOK {
		t.Fatalf("got %d, want 200", status)
	}
}

func TestFormsRejectOversizedMultipartBodies(t *testing.T) {
	app, handler := newContactApp(t)
	app.Post("/api/legal-action", handler.postLegalAction)
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	if err := writer.WriteField("message", strings.Repeat("a", formBodyLimit)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/contact-form", "/api/legal-action"} {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(form.Bytes()))
		req.Header.Set("Content-Type", writer.FormDataContentType())
		resp, err := app.Test(req, -1)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != fiber.StatusRequestEntityTooLarge {
			t.Fatalf("%s: got %d, want 413", path, resp.StatusCode)
		}
	}
}

func TestLegalActionAcceptsUnusualDotsInEmail(t *testing.T) {
	for _, email := range []string{"foo..bar@docomo.ne.jp", "foo.@docomo.ne.jp", ".foo@docomo.ne.jp"} {
		store := &memoryLegalActionStore{}
		app := newLegalActionApp(store)
		form := validLegalActionForm(t, app)
		form.Set("email", email)
		if status, _ := postLegalAction(t, app, form); status != http.StatusCreated {
			t.Fatalf("%s: got %d, want 201", email, status)
		}
		header := (&mail.Address{Address: email}).String()
		parsed, err := mail.ParseAddress(header)
		if err != nil || parsed.Address != email {
			t.Fatalf("receipt header %q does not address %q: %v", header, email, err)
		}
	}
}
