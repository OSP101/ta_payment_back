package handler

import (
	"bytes"
	"context"
	"errors"
	"github.com/fasthttp/websocket"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"ta-payment-back/internal/antivirus"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/auth"
	"ta-payment-back/internal/config"
	"ta-payment-back/internal/mail"
	"ta-payment-back/internal/service"
	"ta-payment-back/internal/storage"
	"ta-payment-back/internal/testutil"
	"testing"
	"time"
)

func TestSupportSocketOriginAndSessionRevocation(t *testing.T) {
	pool := testutil.NewPool(t)
	ctx := context.Background()
	store, e := storage.NewLocal(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	cfg := config.Config{CORSOrigins: "http://support.example.test", JWTSecret: "support-transport-test-secret"}
	svc := service.NewContainer(pool, store, mail.New(config.Config{}), audit.New(pool), cfg, nil, nil)
	user := uuid.New()
	_, e = pool.Exec(ctx, `INSERT INTO users(id,email,first_name,last_name) VALUES($1,$2,'Socket','Test')`, user, user.String()+"@example.test")
	if e != nil {
		t.Fatal(e)
	}
	_, e = pool.Exec(ctx, `INSERT INTO user_roles(user_id,role) VALUES($1,'ta')`, user)
	if e != nil {
		t.Fatal(e)
	}
	sid, e := svc.Sessions.CreateAndSupersede(ctx, user, time.Hour, "127.0.0.1", "test")
	if e != nil {
		t.Fatal(e)
	}
	tokens := auth.NewTokenService(cfg.JWTSecret, "support-test")
	token, e := tokens.Issue(user, []string{"ta"}, sid, time.Hour)
	if e != nil {
		t.Fatal(e)
	}
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler, DisableStartupMessage: true})
	h := &SupportHandler{Svc: svc}
	app.Get("/events", Authenticated(tokens), AccountGuard(svc), h.Events())
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	go func() { _ = app.Listener(ln) }()
	defer app.Shutdown()
	headers := http.Header{"Origin": []string{"http://evil.example.test"}, "Cookie": []string{"access_token=" + token}}
	url := "ws://" + ln.Addr().String() + "/events"
	conn, res, e := websocket.DefaultDialer.Dial(url, headers)
	if conn != nil {
		conn.Close()
	}
	if e == nil || res == nil || res.StatusCode != 403 {
		t.Fatal("foreign origin admitted")
	}
	res.Body.Close()
	headers.Set("Origin", cfg.CORSOrigins)
	conn, _, e = websocket.DefaultDialer.Dial(url, headers)
	if e != nil {
		t.Fatal(e)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
	var event map[string]any
	if e = conn.ReadJSON(&event); e != nil || event["type"] != "invalidate" {
		t.Fatal("missing initial sync", e)
	}
	if e = svc.Sessions.Revoke(ctx, sid, "logout"); e != nil {
		t.Fatal(e)
	}
	_, _, e = conn.ReadMessage()
	if e == nil {
		t.Fatal("revoked socket kept delivering")
	}
	if timeout, ok := e.(net.Error); ok && timeout.Timeout() {
		t.Fatal("revoked socket was not closed within deadline")
	}
}

type supportErrorScanner struct{ err error }

func (s supportErrorScanner) Enabled() bool                         { return true }
func (s supportErrorScanner) Scan(context.Context, io.Reader) error { return s.err }
func TestSupportUploadsFailClosed(t *testing.T) {
	pool := testutil.NewPool(t)
	ctx := context.Background()
	store, e := storage.NewLocal(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	svc := service.NewContainer(pool, store, mail.New(config.Config{}), audit.New(pool), config.Config{}, nil, nil)
	user := uuid.New()
	if _, e = pool.Exec(ctx, `INSERT INTO users(id,email,first_name,last_name) VALUES($1,$2,'Upload','Test')`, user, user.String()+"@example.test"); e != nil {
		t.Fatal(e)
	}
	ticket, e := svc.Support.Create(ctx, user, uuid.New(), "file guard", "")
	if e != nil {
		t.Fatal(e)
	}
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler, BodyLimit: 32 << 20})
	app.Use(func(c *fiber.Ctx) error { c.Locals(string(CtxUserID), user); return c.Next() })
	h := SupportHandler{Svc: svc}
	app.Post("/tickets/:id/attachments", h.Upload)
	var pngBody bytes.Buffer
	_ = png.Encode(&pngBody, image.NewRGBA(image.Rect(0, 0, 4, 4)))
	send := func() int {
		t.Helper()
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		f, err := writer.CreateFormFile("file", "proof.png")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write(pngBody.Bytes())
		_ = writer.Close()
		req := httptest.NewRequest("POST", "/tickets/"+ticket.String()+"/attachments", &body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		res, err := app.Test(req, 10000)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		return res.StatusCode
	}
	if status := send(); status != 503 {
		t.Fatalf("disabled AV: %d", status)
	}
	svc.AV = supportErrorScanner{err: errors.New("synthetic unavailable")}
	if status := send(); status != 503 {
		t.Fatalf("failed AV: %d", status)
	}
	svc.AV = supportErrorScanner{err: &antivirus.ErrInfected{Signature: "synthetic-signature"}}
	if status := send(); status != 422 {
		t.Fatalf("infected: %d", status)
	}
	var count int
	if e = pool.QueryRow(ctx, `SELECT count(*) FROM support_attachments`).Scan(&count); e != nil || count != 0 {
		t.Fatalf("rejected uploads persisted: %d %v", count, e)
	}
	svc.AV = supportErrorScanner{}
	if status := send(); status != 201 {
		t.Fatalf("clean upload: %d", status)
	}
}

func TestSupportAttentionDoesNotExtendIdleSession(t *testing.T) {
	pool := testutil.NewPool(t)
	ctx := context.Background()
	store, e := storage.NewLocal(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	svc := service.NewContainer(pool, store, mail.New(config.Config{}), audit.New(pool), config.Config{}, nil, nil)
	user, session := uuid.New(), uuid.New()
	if _, e = pool.Exec(ctx, `INSERT INTO users(id,email,first_name,last_name) VALUES($1,$2,'Presence','Test')`, user, user.String()+"@example.test"); e != nil {
		t.Fatal(e)
	}
	if _, e = pool.Exec(ctx, `INSERT INTO sessions(id,user_id,expires_at,last_activity_at) VALUES($1,$2,now()+interval '1 hour',now()-interval '2 minutes')`, session, user); e != nil {
		t.Fatal(e)
	}
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler})
	h := SupportHandler{Svc: svc}
	app.Post("/api/v1/support/attention", func(c *fiber.Ctx) error {
		c.Locals(string(CtxUserID), user)
		c.Locals(string(CtxSessionID), session)
		return c.Next()
	}, AccountGuard(svc), h.Attention)
	call := func() int {
		req := httptest.NewRequest("POST", "/api/v1/support/attention", strings.NewReader(`{"client_id":"`+uuid.NewString()+`","sound_ready":true}`))
		req.Header.Set("Content-Type", "application/json")
		res, e := app.Test(req, 10000)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		return res.StatusCode
	}
	var before, after time.Time
	if e = pool.QueryRow(ctx, `SELECT last_activity_at FROM sessions WHERE id=$1`, session).Scan(&before); e != nil {
		t.Fatal(e)
	}
	if status := call(); status != 200 {
		t.Fatal("presence status", status)
	}
	if e = pool.QueryRow(ctx, `SELECT last_activity_at FROM sessions WHERE id=$1`, session).Scan(&after); e != nil || !after.Equal(before) {
		t.Fatal("background presence reset idle clock", before, after, e)
	}
	if _, e = pool.Exec(ctx, `UPDATE sessions SET last_activity_at=now()-interval '16 minutes' WHERE id=$1`, session); e != nil {
		t.Fatal(e)
	}
	if status := call(); status != 401 {
		t.Fatal("idle presence kept receiving", status)
	}
}
