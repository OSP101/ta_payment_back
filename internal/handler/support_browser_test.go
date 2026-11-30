package handler

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/auth"
	"ta-payment-back/internal/config"
	"ta-payment-back/internal/mail"
	"ta-payment-back/internal/rbac"
	"ta-payment-back/internal/service"
	"ta-payment-back/internal/storage"
	"ta-payment-back/internal/testutil"
)

type supportSyntheticScanner struct{}

func (supportSyntheticScanner) Enabled() bool { return true }
func (supportSyntheticScanner) Scan(_ context.Context, r io.Reader) error {
	_, e := io.Copy(io.Discard, r)
	return e
}

// Opt-in real-browser regression: all data lives in a disposable test clone.
func TestSupportBrowser(t *testing.T) {
	if os.Getenv("SUPPORT_BROWSER") != "1" {
		t.Skip("set SUPPORT_BROWSER=1 for full-stack browser checks")
	}
	pool := testutil.NewPool(t)
	ctx := context.Background()
	store, e := storage.NewLocal(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	cfg := config.Config{JWTSecret: "support-browser-synthetic-secret-only", CORSOrigins: "http://localhost:3457", AppBaseURL: "http://localhost:3457", JWTLifetime: time.Hour}
	aud := audit.New(pool)
	svc := service.NewContainer(pool, store, mail.New(config.Config{}), aud, cfg, nil, nil)
	svc.AV = supportSyntheticScanner{}
	tokens := auth.NewTokenService(cfg.JWTSecret, "support-test")
	actors := map[string]map[string]string{}
	for _, role := range []string{"ta", "admin", "staff", "lecturer"} {
		id := uuid.New()
		_, e = pool.Exec(ctx, `INSERT INTO users(id,email,first_name,last_name,profile_completed) VALUES($1,$2,$3,'ทดสอบ',true)`, id, id.String()+"@example.test", role)
		if e != nil {
			t.Fatal(e)
		}
		_, e = pool.Exec(ctx, `INSERT INTO user_roles(user_id,role) VALUES($1,$2::role_code)`, id, role)
		if e != nil {
			t.Fatal(e)
		}
		if role == "lecturer" {
			if _, e = pool.Exec(ctx, `UPDATE users SET ui_theme='dark',ui_locale='en' WHERE id=$1`, id); e != nil {
				t.Fatal(e)
			}
		}
		sid, e := svc.Sessions.CreateAndSupersede(ctx, id, time.Hour, "127.0.0.1", "support-browser")
		if e != nil {
			t.Fatal(e)
		}
		token, e := tokens.Issue(id, []string{role}, sid, time.Hour)
		if e != nil {
			t.Fatal(e)
		}
		actors[role] = map[string]string{"id": id.String(), "token": token}
	}
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler, BodyLimit: 32 << 20, DisableStartupMessage: true})
	Mount(app, svc, tokens, rbac.New(pool), aud)
	listener, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	go func() { _ = app.Listener(listener) }()
	defer app.Shutdown()
	fixture := filepath.Join(t.TempDir(), "fixture.json")
	raw, _ := json.Marshal(map[string]any{"backend": "http://" + listener.Addr().String(), "actors": actors})
	if e = os.WriteFile(fixture, raw, 0600); e != nil {
		t.Fatal(e)
	}
	frontend, e := filepath.Abs("../../../ta_payment_front")
	if e != nil {
		t.Fatal(e)
	}
	cmd := exec.Command("node", "scripts/support.browser.test.mjs")
	cmd.Dir = frontend
	cmd.Env = append(os.Environ(), "SUPPORT_FIXTURE="+fixture)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if e = cmd.Run(); e != nil {
		t.Fatal(e)
	}
}
