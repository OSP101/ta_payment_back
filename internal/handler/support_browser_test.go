package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	if os.Getenv("SUPPORT_BROWSER_ENGINE") == "webkit" {
		cfg.CORSOrigins = "https://localhost:3457"
		cfg.AppBaseURL = "https://localhost:3457"
	}
	aud := audit.New(pool)
	svc := service.NewContainer(pool, store, mail.New(config.Config{}), aud, cfg, nil, nil)
	svc.AV = supportSyntheticScanner{}
	tokens := auth.NewTokenService(cfg.JWTSecret, "support-test")
	actors := map[string]map[string]string{}
	roles := []string{"ta", "admin", "staff", "lecturer"}
	if os.Getenv("SUPPORT_LOAD") == "1" {
		for i := 0; i < 100; i++ {
			roles = append(roles, fmt.Sprintf("load-%03d", i))
		}
	}
	for _, role := range roles {
		id := uuid.New()
		_, e = pool.Exec(ctx, `INSERT INTO users(id,email,first_name,last_name,profile_completed) VALUES($1,$2,$3,'ทดสอบ',true)`, id, id.String()+"@example.test", role)
		if e != nil {
			t.Fatal(e)
		}
		_, e = pool.Exec(ctx, `INSERT INTO user_roles(user_id,role) VALUES($1,$2::role_code)`, id, func() string {
			if strings.HasPrefix(role, "load-") {
				return "ta"
			}
			return role
		}())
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
		token, e := tokens.Issue(id, []string{func() string {
			if strings.HasPrefix(role, "load-") {
				return "ta"
			}
			return role
		}()}, sid, time.Hour)
		if e != nil {
			t.Fatal(e)
		}
		actors[role] = map[string]string{"id": id.String(), "token": token}
	}
	appConfig := fiber.Config{ErrorHandler: ErrorHandler, BodyLimit: 32 << 20, DisableStartupMessage: true}
	if os.Getenv("SUPPORT_LOAD") == "1" {
		appConfig.ProxyHeader = "X-Forwarded-For"
		appConfig.EnableTrustedProxyCheck = true
		appConfig.TrustedProxies = []string{"127.0.0.1"}
	}
	app := fiber.New(appConfig)
	Mount(app, svc, tokens, rbac.New(pool), aud)
	listenAddress := "127.0.0.1:0"
	if os.Getenv("SUPPORT_PROXY") == "1" {
		listenAddress = "0.0.0.0:0"
	} // Disposable synthetic data only; Docker Desktop reaches this host listener.
	listener, e := net.Listen("tcp", listenAddress)
	if e != nil {
		t.Fatal(e)
	}
	go func() { _ = app.Listener(listener) }()
	defer app.Shutdown()
	fixture := filepath.Join(t.TempDir(), "fixture.json")
	var longTicket uuid.UUID
	if os.Getenv("SUPPORT_OPERATIONS_ONLY") == "1" {
		owner := uuid.MustParse(actors["ta"]["id"])
		longTicket = uuid.New()
		if _, e = pool.Exec(ctx, `INSERT INTO support_tickets(id,requester_id,client_id,title,next_seq,change_seq,public_revision) VALUES($1,$2,$3,'Long synthetic history',400,400,400)`, longTicket, owner, uuid.New()); e != nil {
			t.Fatal(e)
		}
		if _, e = pool.Exec(ctx, `INSERT INTO support_messages(id,ticket_id,sender_id,client_id,seq,body,change_seq) SELECT gen_random_uuid(),$1,$2,gen_random_uuid(),g,'Long message '||g,g FROM generate_series(1,400) g`, longTicket, owner); e != nil {
			t.Fatal(e)
		}
	}
	raw, _ := json.Marshal(map[string]any{"backend": fmt.Sprintf("http://127.0.0.1:%d", listener.Addr().(*net.TCPAddr).Port), "actors": actors, "long_ticket": longTicket})
	if e = os.WriteFile(fixture, raw, 0600); e != nil {
		t.Fatal(e)
	}
	frontend, e := filepath.Abs("../../../ta_payment_front")
	if e != nil {
		t.Fatal(e)
	}
	script := "scripts/support.browser.test.mjs"
	if os.Getenv("SUPPORT_LOAD") == "1" {
		script = "scripts/support.load.test.mjs"
	}
	if os.Getenv("SUPPORT_PROXY") == "1" {
		script = "scripts/support.proxy.test.mjs"
	}
	cmd := exec.Command("node", script)
	cmd.Dir = frontend
	cmd.Env = append(os.Environ(), "SUPPORT_FIXTURE="+fixture)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if e = cmd.Run(); e != nil {
		t.Fatal(e)
	}
}
