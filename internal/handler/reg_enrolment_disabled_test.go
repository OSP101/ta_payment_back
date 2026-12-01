package handler

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
)

// Invalid requests must be validated by the enabled route before touching
// the service/database. Both providers remain selectable by valid clients.
func TestRegEnrolmentEnabledValidatesRequests(t *testing.T) {
	if !regEnrolmentEnabled {
		t.Fatal("REG retrieval must be enabled")
	}
	app := fiber.New()
	h := &TeachingHandler{}
	app.Post("/terms/:id/reg-enrolment", h.StartRegEnrolment)
	for _, tc := range []struct{ path, body string }{
		{"/terms/invalid/reg-enrolment", `{"scope":"all","source":"new"}`},
		{"/terms/invalid/reg-enrolment", `{"scope":"requested","source":"legacy"}`},
		{"/terms/00000000-0000-0000-0000-000000000001/reg-enrolment", `{"scope":"invalid","source":"new"}`},
		{"/terms/00000000-0000-0000-0000-000000000001/reg-enrolment", `{"scope":"all","source":"unknown"}`},
	} {
		req := httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("%s status=%d, want 400", tc.path, res.StatusCode)
		}
	}
}
