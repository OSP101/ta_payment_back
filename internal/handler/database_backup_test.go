package handler

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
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

func TestDatabaseBackupRoutesRolesAndMaintenance(t *testing.T) {
	pool := testutil.NewPool(t)
	ctx := context.Background()
	store, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	aud := audit.New(pool)
	svc := service.NewContainer(pool, store, mail.New(config.Config{}), aud, config.Config{JWTSecret: "backup-route-test"}, nil, nil)
	type identity struct {
		id, sid uuid.UUID
		role    string
	}
	people := map[string]identity{}
	for _, role := range []string{"staff", "ta"} {
		id := uuid.New()
		if _, err = pool.Exec(ctx, `INSERT INTO users(id,email,first_name,last_name,is_active) VALUES($1,$2,'Backup','Test',true)`, id, id.String()+"@example.test"); err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `INSERT INTO user_roles(user_id,role) VALUES($1,$2::role_code)`, id, role); err != nil {
			t.Fatal(err)
		}
		sid, err := svc.Sessions.CreateAndSupersede(ctx, id, time.Hour, "127.0.0.1", "backup-test")
		if err != nil {
			t.Fatal(err)
		}
		people[role] = identity{id, sid, role}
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
	request := func(actor, method, path string) int {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/settings/backup"+path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Test-Actor", actor)
		res, err := app.Test(req, 10000)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		t.Logf("%s %s %s: %d %s", actor, method, path, res.StatusCode, raw)
		return res.StatusCode
	}
	for _, path := range []string{"/export", "/preview", "/restore"} {
		if status := request("", "POST", path); status != 401 {
			t.Fatalf("anonymous: %d", status)
		}
		if status := request("ta", "POST", path); status != 403 {
			t.Fatalf("TA: %d", status)
		}
	}
	if status := request("staff", "GET", ""); status != 200 {
		t.Fatalf("staff status: %d", status)
	}
	if status := request("staff", "POST", "/export"); status != 400 {
		t.Fatalf("accepted missing confirmation: %d", status)
	}
	svc.DatabaseBackup.Access.Lock()
	status := request("staff", "GET", "")
	svc.DatabaseBackup.Access.Unlock()
	if status != 503 {
		t.Fatalf("maintenance did not block requests: %d", status)
	}
}
