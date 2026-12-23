package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/config"
	"ta-payment-back/internal/mail"
	"ta-payment-back/internal/rbac"
	"ta-payment-back/internal/service"
	"ta-payment-back/internal/storage"
	"ta-payment-back/internal/testutil"
)

func TestCourseCodePolicyRoutes(t *testing.T) {
	pool := testutil.NewPool(t)
	ctx := context.Background()
	store, e := storage.NewLocal(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	aud := audit.New(pool)
	svc := service.NewContainer(pool, store, mail.New(config.Config{}), aud, config.Config{}, nil, nil)
	type person struct {
		id, sid uuid.UUID
		role    string
	}
	people := map[string]person{}
	for _, role := range []string{"staff", "admin", "ta", "lecturer"} {
		id := uuid.New()
		if _, e = pool.Exec(ctx, `INSERT INTO users(id,email,first_name,last_name,is_active,profile_completed) VALUES($1,$2,'Policy','Test',true,true)`, id, id.String()+"@example.test"); e != nil {
			t.Fatal(e)
		}
		if _, e = pool.Exec(ctx, `INSERT INTO user_roles(user_id,role) VALUES($1,$2::role_code)`, id, role); e != nil {
			t.Fatal(e)
		}
		sid, e := svc.Sessions.CreateAndSupersede(ctx, id, time.Hour, "127.0.0.1", "test")
		if e != nil {
			t.Fatal(e)
		}
		people[role] = person{id, sid, role}
	}
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler})
	MountAPI(app.Group("/api/v1"), svc, nil, func(c *fiber.Ctx) error {
		p, ok := people[c.Get("X-Test-Actor")]
		if !ok {
			return c.SendStatus(401)
		}
		c.Locals(string(CtxUserID), p.id)
		c.Locals(string(CtxSessionID), p.sid)
		c.Locals(string(CtxRoles), []string{p.role})
		return c.Next()
	}, rbac.New(pool), aud)
	request := func(actor, method, path string, body any) (int, []byte) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, "/api/v1/settings/course-codes"+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Test-Actor", actor)
		res, e := app.Test(req, 10000)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, b
	}
	for _, actor := range []string{"staff", "admin", "ta", "lecturer"} {
		code, raw := request(actor, "GET", "", nil)
		if code != 200 {
			t.Fatalf("read %s: %d %s", actor, code, raw)
		}
	}
	for _, actor := range []string{"", "ta", "lecturer"} {
		code, _ := request(actor, "PUT", "", map[string]any{})
		want := 403
		if actor == "" {
			want = 401
		}
		if code != want {
			t.Fatalf("write %s %d", actor, code)
		}
	}
	for _, actor := range []string{"staff", "admin"} {
		_, raw := request(actor, "GET", "", nil)
		var p service.CourseCodePolicy
		if e = json.Unmarshal(raw, &p); e != nil {
			t.Fatal(e)
		}
		p.Rules = append(p.Rules, service.CourseCodeRule{ID: uuid.NewString(), Name: actor, Kind: "prefix", Prefix: map[string]string{"staff": "ABC", "admin": "XYZ"}[actor], Digits: 7})
		code, b := request(actor, "PUT", "", service.CourseCodePolicyUpdate{Version: p.Version, Rules: p.Rules, Reason: "เพิ่มเงื่อนไขรหัสใหม่"})
		if code != 200 {
			t.Fatalf("write %s %d %s", actor, code, b)
		}
	}
	for _, actor := range []string{"ta", "lecturer"} {
		code, _ := request(actor, "GET", "/history", nil)
		if code != 403 {
			t.Fatalf("private history %s %d", actor, code)
		}
	}
	code, raw := request("staff", "GET", "/history", nil)
	if code != 200 {
		t.Fatalf("history %d %s", code, raw)
	}
	var result struct {
		Items []service.CourseCodePolicyHistory `json:"items"`
	}
	if e = json.Unmarshal(raw, &result); e != nil || len(result.Items) != 3 {
		t.Fatalf("history: %s %v", raw, e)
	}
	if code, _ := request("staff", "GET", "/history?offset=-1", nil); code != 400 {
		t.Fatal("negative history offset")
	}
}
