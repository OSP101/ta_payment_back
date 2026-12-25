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

func TestAdminOfficerRoutes(t *testing.T) {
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
	views := map[string]string{}
	request := func(actor, method, path string, body any) (int, []byte) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, "/api/v1/settings/admin-officers"+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Test-Actor", actor)
		req.Header.Set("X-Edit-Views", views[actor])
		res, e := app.Test(req, 10000)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		if view := res.Header.Get("X-Edit-Views"); view != "" {
			views[actor] = view
		}
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, b
	}

	for _, actor := range []string{"", "ta", "lecturer"} {
		for _, method := range []string{"POST", "DELETE"} {
			path := ""
			if method == "DELETE" {
				path = "/" + uuid.NewString()
			}
			code, raw := request(actor, method, path, map[string]any{"title": "Test"})
			want := 403
			if actor == "" {
				want = 401
			}
			if code != want {
				t.Fatalf("unauthorized %s %s: %d %s", actor, method, code, raw)
			}
		}
	}
	for _, actor := range []string{"staff", "admin"} {
		if code, raw := request(actor, "GET", "?include_inactive=1", nil); code != 200 {
			t.Fatalf("list: %d %s", code, raw)
		}
		code, raw := request(actor, "POST", "", map[string]any{"title": "ตำแหน่งทดสอบ", "is_active": false})
		if code != 200 {
			t.Fatalf("create %s: %d %s", actor, code, raw)
		}
		var position service.AdminOfficer
		if err := json.Unmarshal(raw, &position); err != nil {
			t.Fatal(err)
		}
		if position.ID == uuid.Nil {
			t.Fatal("missing ID")
		}
		position.Title = "แก้ไขตำแหน่งทดสอบ"
		code, raw = request(actor, "POST", "", position)
		if code != 200 {
			t.Fatalf("update: %d %s", code, raw)
		}
		code, raw = request(actor, "DELETE", "/"+position.ID.String(), nil)
		if code != 200 {
			t.Fatalf("delete: %d %s", code, raw)
		}
		code, raw = request(actor, "DELETE", "/invalid", nil)
		if code != 400 {
			t.Fatalf("invalid ID: %d %s", code, raw)
		}
	}
}
