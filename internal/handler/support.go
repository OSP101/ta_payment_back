package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/contrib/websocket"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"ta-payment-back/internal/service"
	"ta-payment-back/internal/support"
)

type SupportHandler struct{ Svc *service.Container }

func supportError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, support.ErrForbidden):
		return fiber.NewError(403, err.Error())
	case errors.Is(err, support.ErrConflict):
		return fiber.NewError(409, err.Error())
	case errors.Is(err, support.ErrRate), errors.Is(err, support.ErrQuota):
		return fiber.NewError(429, err.Error())
	case errors.Is(err, support.ErrInvalid), errors.Is(err, support.ErrFile):
		return fiber.NewError(400, err.Error())
	}
	return err
}
func supportID(c *fiber.Ctx) (uuid.UUID, error) {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return id, supportError(support.ErrInvalid)
	}
	return id, nil
}
func (h *SupportHandler) Attention(c *fiber.Ctx) error {
	var in struct {
		Client uuid.UUID `json:"client_id"`
		Sound  bool      `json:"sound_ready"`
	}
	if err := c.BodyParser(&in); err != nil {
		return fiber.ErrBadRequest
	}
	session, _ := c.Locals(string(CtxSessionID)).(uuid.UUID)
	page, err := h.Svc.Support.Attention(c.UserContext(), UserID(c), session, in.Client, in.Sound)
	if err != nil {
		return supportError(err)
	}
	c.Set("Cache-Control", "private, no-store")
	return c.JSON(page)
}
func (h *SupportHandler) Meta(c *fiber.Ctx) error {
	m, e := h.Svc.Support.Meta(c.UserContext(), UserID(c))
	if e != nil {
		return supportError(e)
	}
	return c.JSON(m)
}
func (h *SupportHandler) List(c *fiber.Ctx) error {
	v, e := h.Svc.Support.List(c.UserContext(), UserID(c), c.Query("desk") == "1")
	if e != nil {
		return supportError(e)
	}
	return c.JSON(v)
}
func (h *SupportHandler) Create(c *fiber.Ctx) error {
	var in struct {
		ClientID    uuid.UUID `json:"client_id"`
		Title       string    `json:"title"`
		ContextPath string    `json:"context_path"`
	}
	if e := c.BodyParser(&in); e != nil {
		return fiber.ErrBadRequest
	}
	id, e := h.Svc.Support.Create(c.UserContext(), UserID(c), in.ClientID, in.Title, in.ContextPath)
	if e != nil {
		return supportError(e)
	}
	return c.Status(201).JSON(fiber.Map{"id": id})
}
func (h *SupportHandler) Messages(c *fiber.Ctx) error {
	id, e := supportID(c)
	if e != nil {
		return e
	}
	before, e := strconv.ParseInt(c.Query("before", "0"), 10, 64)
	if e != nil || before < 0 {
		return fiber.ErrBadRequest
	}
	q := support.MessageQuery{Before: before, Search: c.Query("q")}
	if c.Query("since") != "" {
		n, err := strconv.ParseInt(c.Query("since"), 10, 64)
		if err != nil || n < 0 {
			return fiber.ErrBadRequest
		}
		q.Since = &n
	}
	if c.Query("around") != "" {
		n, err := uuid.Parse(c.Query("around"))
		if err != nil {
			return fiber.ErrBadRequest
		}
		q.Around = &n
	}
	v, e := h.Svc.Support.LoadMessages(c.UserContext(), UserID(c), id, q)
	if e != nil {
		return supportError(e)
	}
	c.Set("Cache-Control", "private, no-store")
	return c.JSON(v)
}
func (h *SupportHandler) Send(c *fiber.Ctx) error {
	id, e := supportID(c)
	if e != nil {
		return e
	}
	var in support.SendInput
	if e = c.BodyParser(&in); e != nil {
		return fiber.ErrBadRequest
	}
	v, e := h.Svc.Support.Send(c.UserContext(), UserID(c), id, in)
	if e != nil {
		return supportError(e)
	}
	return c.Status(201).JSON(v)
}
func (h *SupportHandler) Read(c *fiber.Ctx) error {
	id, e := supportID(c)
	if e != nil {
		return e
	}
	var in struct {
		Seq int64 `json:"seq"`
	}
	if e = c.BodyParser(&in); e != nil {
		return fiber.ErrBadRequest
	}
	return supportError(h.Svc.Support.Read(c.UserContext(), UserID(c), id, in.Seq))
}
func (h *SupportHandler) Update(c *fiber.Ctx) error {
	id, e := supportID(c)
	if e != nil {
		return e
	}
	var in struct {
		Status string `json:"status"`
		Claim  bool   `json:"claim"`
	}
	if e = c.BodyParser(&in); e != nil {
		return fiber.ErrBadRequest
	}
	if e = h.Svc.Support.Update(c.UserContext(), UserID(c), id, in.Status, in.Claim); e != nil {
		return supportError(e)
	}
	return c.JSON(fiber.Map{"ok": true})
}
func (h *SupportHandler) Agents(c *fiber.Ctx) error {
	v, e := h.Svc.Support.Agents(c.UserContext(), UserID(c))
	if e != nil {
		return supportError(e)
	}
	return c.JSON(v)
}
func (h *SupportHandler) SetAgent(c *fiber.Ctx) error {
	id, e := supportID(c)
	if e != nil {
		return e
	}
	var in struct {
		Enabled bool `json:"enabled"`
	}
	if e = c.BodyParser(&in); e != nil {
		return fiber.ErrBadRequest
	}
	if e = h.Svc.Support.SetAgent(c.UserContext(), UserID(c), id, in.Enabled); e != nil {
		return supportError(e)
	}
	return c.JSON(fiber.Map{"ok": true})
}

// Bound expensive image/PDF parsing and antivirus work across concurrent users.
var supportUploadSlots = make(chan struct{}, 2)

func (h *SupportHandler) MessageAction(c *fiber.Ctx) error {
	ticket, e := supportID(c)
	if e != nil {
		return e
	}
	id, e := uuid.Parse(c.Params("message"))
	if e != nil {
		return fiber.ErrBadRequest
	}
	var in struct {
		Action   string `json:"action"`
		Body     string `json:"body"`
		Emoji    string `json:"emoji"`
		Revision int    `json:"revision"`
	}
	if e = c.BodyParser(&in); e != nil {
		return fiber.ErrBadRequest
	}
	m, e := h.Svc.Support.Mutate(c.UserContext(), UserID(c), ticket, id, in.Action, in.Body, in.Emoji, in.Revision)
	if e != nil {
		return supportError(e)
	}
	return c.JSON(m)
}
func (h *SupportHandler) Discard(c *fiber.Ctx) error {
	id, e := supportID(c)
	if e != nil {
		return e
	}
	return supportError(h.Svc.Support.DiscardAttachment(c.UserContext(), UserID(c), id))
}
func (h *SupportHandler) Upload(c *fiber.Ctx) error {
	ticket, e := supportID(c)
	if e != nil {
		return e
	}
	user := UserID(c)
	if e = h.Svc.Support.AdmitUpload(c.UserContext(), user, ticket); e != nil {
		return supportError(e)
	}
	if h.Svc.AV == nil || !h.Svc.AV.Enabled() {
		return fiber.NewError(503, "ระบบตรวจไวรัสไม่พร้อมใช้งาน กรุณาลองใหม่ภายหลัง")
	}
	if len(c.Body()) > support.MaxFileBytes+65536 {
		return fiber.ErrRequestEntityTooLarge
	}
	form, e := c.MultipartForm()
	if e != nil || len(form.File) != 1 || len(form.File["file"]) != 1 {
		return fiber.ErrBadRequest
	}
	file := form.File["file"][0]
	if file.Size < 1 || file.Size > support.MaxFileBytes {
		return supportError(support.ErrFile)
	}
	select {
	case supportUploadSlots <- struct{}{}:
		defer func() { <-supportUploadSlots }()
	default:
		return fiber.NewError(429, "ระบบกำลังตรวจไฟล์ กรุณาลองใหม่สักครู่")
	}
	r, e := file.Open()
	if e != nil {
		return e
	}
	defer r.Close()
	body, e := io.ReadAll(io.LimitReader(r, support.MaxFileBytes+1))
	if e != nil {
		return e
	}
	if len(body) > support.MaxFileBytes {
		return fiber.ErrRequestEntityTooLarge
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 15*time.Second)
	defer cancel()
	if e = h.Svc.ScanUpload(ctx, user, "support_attachment", file.Filename, body); e != nil {
		return e
	}
	name, kind, body, e := support.ValidateFile(file.Filename, body)
	if e != nil {
		return supportError(e)
	}
	key, size, e := h.Svc.Storage.Save("support", name, bytes.NewReader(body))
	if e != nil {
		return e
	}
	a := support.Attachment{ID: uuid.New(), Filename: name, MIME: kind, Size: size, Key: key}
	if e = h.Svc.Support.SaveAttachment(ctx, user, ticket, a); e != nil {
		if cleanup := h.Svc.Storage.Delete(key); cleanup != nil {
			if queued := h.Svc.Support.QueueOrphan(c.UserContext(), key); queued != nil {
				return queued
			}
		}
		return supportError(e)
	}
	return c.Status(201).JSON(a)
}
func (h *SupportHandler) Download(c *fiber.Ctx) error {
	id, e := supportID(c)
	if e != nil {
		return e
	}
	a, e := h.Svc.Support.Attachment(c.UserContext(), UserID(c), id)
	if e != nil {
		return supportError(e)
	}
	r, e := h.Svc.Storage.Open(a.Key)
	if e != nil {
		return fiber.ErrNotFound
	}
	c.Set("Content-Type", a.MIME)
	c.Set("X-Content-Type-Options", "nosniff")
	c.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	c.Set("Cache-Control", "private, no-store")
	disposition := "attachment"
	if strings.HasPrefix(a.MIME, "image/") {
		disposition = "inline"
	}
	c.Set("Content-Disposition", contentDisposition(disposition, a.Filename))
	return c.SendStream(r)
}

func (h *SupportHandler) Events() fiber.Handler {
	ws := websocket.New(func(c *websocket.Conn) {
		defer c.Close()
		if release, ok := c.Locals("support_release").(func()); ok {
			defer release()
		}
		user, _ := c.Locals(string(CtxUserID)).(uuid.UUID)
		sid, _ := c.Locals(string(CtxSessionID)).(uuid.UUID)
		c.SetReadLimit(1024)
		_ = c.SetReadDeadline(time.Now().Add(45 * time.Second))
		c.SetPongHandler(func(string) error { return c.SetReadDeadline(time.Now().Add(45 * time.Second)) })
		done := make(chan struct{})
		go func() {
			defer close(done)
			lastTyping := time.Time{}
			for {
				_, body, e := c.ReadMessage()
				if e != nil {
					return
				}
				var in struct {
					Type   string    `json:"type"`
					Ticket uuid.UUID `json:"ticket_id"`
				}
				if json.Unmarshal(body, &in) != nil || in.Type != "typing" || time.Since(lastTyping) < 2*time.Second {
					continue
				}
				lastTyping = time.Now()
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				_ = h.Svc.Support.Typing(ctx, user, in.Ticket)
				cancel()
			}
		}()
		// Fiber pools its websocket wrapper after this callback returns. Close
		// and join the reader first, including any in-flight typing operation.
		rawConn := c.UnderlyingConn()
		// fasthttp's default hijackConn.Close is deliberately a no-op until
		// the handler returns. Close its socket to unblock ReadMessage before
		// joining; otherwise waiting for the reader would delay revocation.
		if hijacked, ok := rawConn.(interface{ UnsafeConn() net.Conn }); ok {
			rawConn = hijacked.UnsafeConn()
		}
		defer func() { _ = rawConn.Close(); <-done }()
		wake, stop := h.Svc.Support.Watch()
		defer stop()
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		version := ""
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			var valid bool
			e := h.Svc.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM sessions s JOIN users u ON u.id=s.user_id WHERE s.id=$1 AND s.user_id=$2 AND s.revoked_at IS NULL AND s.expires_at>now() AND s.last_activity_at>now()-make_interval(secs => $3) AND u.is_active AND u.deleted_at IS NULL AND NOT u.must_change_password
   AND (NOT $4 OR u.totp_enabled_at IS NOT NULL OR NOT EXISTS(SELECT 1 FROM user_roles WHERE user_id=u.id AND role IN ('staff','admin'))))`, sid, user, service.IdleTimeout.Seconds(), h.Svc.Cfg.MFAMandatoryEnforced && !h.Svc.Cfg.IsDemoSlot).Scan(&valid)
			var next string
			if e == nil && valid {
				next, e = h.Svc.Support.Version(ctx, user)
			}
			cancel()
			if e != nil || !valid {
				return
			}
			_ = c.SetWriteDeadline(time.Now().Add(3 * time.Second))
			if next != version {
				if e = c.WriteJSON(fiber.Map{"type": "invalidate", "version": next}); e != nil {
					return
				}
				version = next
			}
			if e = c.WriteControl(websocket.PingMessage, nil, time.Now().Add(3*time.Second)); e != nil {
				return
			}
			select {
			case <-done:
				return
			case signal := <-wake:
				if signal.Ticket != uuid.Nil && signal.User != user {
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					_, allowed := h.Svc.Support.Access(ctx, user, signal.Ticket)
					cancel()
					if allowed == nil {
						_ = c.SetWriteDeadline(time.Now().Add(3 * time.Second))
						if c.WriteJSON(fiber.Map{"type": "typing", "ticket_id": signal.Ticket}) != nil {
							return
						}
					}
				}
			case <-tick.C:
			}
		}
	}, websocket.Config{HandshakeTimeout: 5 * time.Second, RecoverHandler: func(c *websocket.Conn) {
		if recover() != nil {
			_ = c.Close()
		}
	}})
	return func(c *fiber.Ctx) error {
		if !websocket.IsWebSocketUpgrade(c) {
			return fiber.ErrUpgradeRequired
		}
		origin := c.Get("Origin")
		allowed := false
		for _, v := range strings.Split(h.Svc.Cfg.CORSOrigins, ",") {
			if origin != "" && origin == strings.TrimSpace(v) {
				allowed = true
			}
		}
		if !allowed {
			return fiber.ErrForbidden
		}
		if _, e := h.Svc.Support.Meta(c.UserContext(), UserID(c)); e != nil {
			return supportError(e)
		}
		release, ok := h.Svc.Support.AdmitSocket(UserID(c))
		if !ok {
			return fiber.ErrTooManyRequests
		}
		c.Locals("support_release", release)
		if err := ws(c); err != nil {
			release()
			return err
		}
		return nil
	}
}
