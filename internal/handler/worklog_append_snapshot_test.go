package handler

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"ta-payment-back/internal/testutil"
)

func TestWorklogAppendAfterCourseChangeRetainsUpdateAndReceiptGuards(t *testing.T) {
	pool := testutil.NewPool(t)
	ctx := context.Background()
	ta, outsider, lecturer, term, course, section, request, assignment := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []uuid.UUID{ta, outsider, lecturer} {
		exec(`INSERT INTO users(id,email,first_name,last_name) VALUES($1,$2,'synthetic','batch')`, id, id.String()+"@example.test")
	}
	exec(`INSERT INTO academic_terms(id,academic_year,semester) VALUES($1,2569,1)`, term)
	exec(`INSERT INTO teaching_courses(id,term_id,code,name_th,level,credits,lecture_hrs,lab_hrs,self_hrs) VALUES($1,$2,'BATCHTEST','synthetic','undergrad',3,3,0,0)`, course, term)
	exec(`INSERT INTO sections(id,teaching_course_id,sec_no,track) VALUES($1,$2,'1','regular')`, section, course)
	exec(`INSERT INTO ta_requests(id,teaching_course_id,lecturer_id,reimburse_scope,status) VALUES($1,$2,$3,'both','approved')`, request, course, lecturer)
	exec(`INSERT INTO ta_request_assignments(id,request_id,section_id,ta_id,level) VALUES($1,$2,$3,$4,'undergrad')`, assignment, request, section, ta)

	actor := ta
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler})
	app.Use(func(c *fiber.Ctx) error { c.Locals(string(CtxUserID), actor); return c.Next() })
	guard := ConcurrentEdits(pool, "synthetic-key")
	path := "/api/v1/assignments/" + assignment.String() + "/worklog"
	app.Get("/api/v1/assignments/:id/worklog", guard, func(c *fiber.Ctx) error { return c.JSON([]string{}) })
	calls := 0
	app.Put("/api/v1/assignments/:id/worklog", guard, func(c *fiber.Ctx) error {
		calls++
		_, err := pool.Exec(ctx, `UPDATE teaching_courses SET name_th=$2 WHERE id=$1`, course, uuid.NewString())
		if err != nil {
			return err
		}
		return c.JSON(fiber.Map{"id": uuid.NewString()})
	})
	app.Post("/api/v1/assignments/:id/worklog/submit", guard, func(c *fiber.Ctx) error { t.Error("stale submission reached handler"); return c.SendStatus(200) })
	read, err := app.Test(httptest.NewRequest("GET", path, nil))
	if err != nil {
		t.Fatal(err)
	}
	read.Body.Close()
	view := read.Header.Get("X-Edit-Views")
	exec(`UPDATE teaching_courses SET name_th='changed by another writer' WHERE id=$1`, course)
	key := uuid.NewString()
	for _, step := range []struct {
		method, url, body, key string
		want                   int
	}{
		{"PUT", path, `{}`, key, 200},
		{"PUT", path, `{}`, key, 409},              // Successful creation cannot be replayed.
		{"PUT", path, `{}`, uuid.NewString(), 200}, // Another new entry still appends.
		{"PUT", path, `{"id":"` + uuid.NewString() + `"}`, uuid.NewString(), 409},
		{"POST", path + "/submit", `{}`, uuid.NewString(), 409},
	} {
		req := httptest.NewRequest(step.method, step.url, strings.NewReader(step.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Edit-Views", view)
		req.Header.Set("Idempotency-Key", step.key)
		response, err := app.Test(req, -1)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != step.want {
			t.Fatalf("%s %s: got %d want %d", step.method, step.body, response.StatusCode, step.want)
		}
	}
	if calls != 2 {
		t.Fatalf("write handler called %d times", calls)
	}
}
