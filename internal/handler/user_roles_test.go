package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/config"
	"ta-payment-back/internal/mail"
	"ta-payment-back/internal/pii"
	"ta-payment-back/internal/rbac"
	"ta-payment-back/internal/service"
	"ta-payment-back/internal/storage"
	"ta-payment-back/internal/testutil"
)

func TestUserRoles_RealRoutesAndRevokedSession(t *testing.T) {
	pool := testutil.NewPool(t)
	ctx := context.Background()
	store, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := pii.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	aud := audit.New(pool)
	svc := service.NewContainer(pool, store, mail.New(config.Config{}), aud, config.Config{JWTSecret: "role-route-test-secret"}, nil, cipher)
	type identity struct {
		id, sid uuid.UUID
		role    string
	}
	people := map[string]identity{}
	for _, role := range []string{"admin", "staff", "lecturer", "ta"} {
		id := uuid.New()
		if _, err = pool.Exec(ctx, `INSERT INTO users(id,email,first_name,last_name,is_active) VALUES($1,$2,'Role','Test',true)`, id, id.String()+"@example.test"); err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `INSERT INTO user_roles(user_id,role) VALUES($1,$2::role_code)`, id, role); err != nil {
			t.Fatal(err)
		}
		sid, e := svc.Sessions.CreateAndSupersede(ctx, id, time.Hour, "127.0.0.1", "test")
		if e != nil {
			t.Fatal(e)
		}
		people[role] = identity{id, sid, role}
	}
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler})
	MountAPI(app.Group("/api/v1"), svc, nil, func(c *fiber.Ctx) error {
		p := people[c.Get("X-Test-Actor")]
		c.Locals(string(CtxUserID), p.id)
		c.Locals(string(CtxSessionID), p.sid)
		c.Locals(string(CtxRoles), []string{p.role})
		return c.Next()
	}, rbac.New(pool), aud)
	request := func(actor, method, path, body, views string) (int, string, string) {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Test-Actor", actor)
		if views != "" {
			req.Header.Set("X-Edit-Views", views)
		}
		res, e := app.Test(req, 10000)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		raw, e := io.ReadAll(res.Body)
		if e != nil {
			t.Fatal(e)
		}
		return res.StatusCode, string(raw), res.Header.Get("X-Edit-Views")
	}
	target := people["staff"].id.String()
	for _, actor := range []string{"staff", "lecturer", "ta"} {
		for _, method := range []string{"GET", "POST"} {
			path := "/users/" + target + "/role-change"
			if method == "POST" {
				path = "/users/" + target + "/roles"
			}
			status, raw, _ := request(actor, method, path, `{}`, "")
			if status != 403 {
				t.Fatalf("%s %s: %d %s", actor, method, status, raw)
			}
		}
	}
	status, raw, views := request("admin", "GET", "/users/"+target+"/role-change", "", "")
	if status != 200 || views == "" {
		t.Fatalf("context: %d %s views=%s", status, raw, views)
	}
	input := map[string]any{"roles": []string{"lecturer"}, "expected_roles": []string{"staff"}, "reason": "เปลี่ยนหน้าที่ตามคำสั่ง"}
	encoded, _ := json.Marshal(input)
	status, raw, _ = request("admin", "POST", "/users/"+target+"/roles", string(encoded), views)
	if status != 400 {
		t.Fatalf("missing TOTP: %d %s", status, raw)
	}
	key, e := totp.Generate(totp.GenerateOpts{Issuer: "test", AccountName: "admin@example.test"})
	if e != nil {
		t.Fatal(e)
	}
	admin := people["admin"].id
	secret, e := cipher.Seal(admin[:], []byte(key.Secret()))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = pool.Exec(ctx, `UPDATE users SET totp_secret_enc=$2,totp_enabled_at=NOW(),totp_last_step=NULL WHERE id=$1`, admin, secret); e != nil {
		t.Fatal(e)
	}
	code, e := totp.GenerateCode(key.Secret(), time.Now())
	if e != nil {
		t.Fatal(e)
	}
	input["code"] = code
	encoded, _ = json.Marshal(input)
	status, raw, _ = request("admin", "POST", "/users/"+target+"/roles", string(encoded), views)
	if status != 200 {
		t.Fatalf("role change: %d %s", status, raw)
	}
	status, raw, _ = request("staff", "GET", "/me", "", "")
	if status != 401 {
		t.Fatalf("old session still accepted: %d %s", status, raw)
	}
	// Profile PATCH cannot reintroduce role changes without step-up.
	_, _, views = request("admin", "GET", "/users/"+target, "", "")
	status, raw, _ = request("admin", "PATCH", "/users/"+target, `{"roles":["admin"]}`, views)
	if status != 400 {
		t.Fatalf("legacy role PATCH: %d %s", status, raw)
	}
	// The actual route exposes a specific last-admin refusal.
	_, _, views = request("admin", "GET", "/users/"+admin.String()+"/role-change", "", "")
	status, raw, _ = request("admin", "POST", "/users/"+admin.String()+"/deactivate", `{"confirm_email":"`+admin.String()+`@example.test"}`, views)
	if status != 409 || !strings.Contains(raw, "คนสุดท้าย") {
		t.Fatalf("last admin: %d %s", status, raw)
	}
}
