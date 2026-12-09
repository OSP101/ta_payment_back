package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"ta-payment-back/internal/service"
	"ta-payment-back/internal/support"
)

type ScheduleChangeHandler struct{ Svc *service.Container }

func (h *ScheduleChangeHandler) List(c *fiber.Ctx) error {
	term, err := uuid.Parse(c.Query("term_id"))
	if err != nil {
		return fiber.ErrBadRequest
	}
	out, err := h.Svc.Workload.ListScheduleChanges(c.UserContext(), UserID(c), term)
	if err != nil {
		return err
	}
	return c.JSON(out)
}
func (h *ScheduleChangeHandler) ForTicket(c *fiber.Ctx) error {
	ticket, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.ErrBadRequest
	}
	out, err := h.Svc.Workload.ScheduleChangeForTicket(c.UserContext(), UserID(c), ticket)
	if err != nil {
		return err
	}
	return c.JSON(out)
}
func (h *ScheduleChangeHandler) Decide(c *fiber.Ctx) error {
	ticket, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.ErrBadRequest
	}
	var in struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err = c.BodyParser(&in); err != nil {
		return fiber.ErrBadRequest
	}
	if err = h.Svc.Workload.DecideScheduleChange(c.UserContext(), UserID(c), ticket, in.Decision, in.Reason); err != nil {
		return supportError(err)
	}
	return c.JSON(fiber.Map{"ok": true})
}
func (h *ScheduleChangeHandler) Create(c *fiber.Ctx) error {
	if h.Svc.AV == nil || !h.Svc.AV.Enabled() {
		return fiber.NewError(503, "ระบบตรวจไวรัสไม่พร้อมใช้งาน กรุณาลองใหม่ภายหลัง")
	}
	if len(c.Body()) > support.MaxFileBytes+65536 {
		return fiber.ErrRequestEntityTooLarge
	}
	form, err := c.MultipartForm()
	if err != nil || len(form.File) != 1 || len(form.File["file"]) != 1 || len(form.Value["input"]) != 1 {
		return fiber.ErrBadRequest
	}
	var in service.ScheduleChangeInput
	if err = json.Unmarshal([]byte(form.Value["input"][0]), &in); err != nil {
		return fiber.ErrBadRequest
	}
	access, err := h.Svc.Workload.ScheduleChangeAccess(c.UserContext(), UserID(c), in.TermID)
	if err != nil {
		return err
	}
	if !access.CanRequest {
		return fiber.NewError(409, func() string {
			if access.Reason != "" {
				return access.Reason
			}
			return "ยังไม่ออกใบแต่งตั้ง กรุณาติดต่อเจ้าหน้าที่ผ่านช่องทางปกติเพื่อรีเซ็ตข้อมูล"
		}())
	}
	file := form.File["file"][0]
	if file.Size < 1 || file.Size > support.MaxFileBytes || !strings.HasSuffix(strings.ToLower(file.Filename), ".pdf") {
		return fiber.NewError(400, "ต้องแนบ PDF ตารางเรียนจาก REG ขนาดไม่เกิน 10 MB")
	}
	select {
	case supportUploadSlots <- struct{}{}:
		defer func() { <-supportUploadSlots }()
	default:
		return fiber.NewError(429, "ระบบกำลังตรวจไฟล์ กรุณาลองใหม่สักครู่")
	}
	r, err := file.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	body, err := io.ReadAll(io.LimitReader(r, support.MaxFileBytes+1))
	if err != nil {
		return err
	}
	if len(body) > support.MaxFileBytes {
		return fiber.ErrRequestEntityTooLarge
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 20*time.Second)
	defer cancel()
	if err = h.Svc.ScanUpload(ctx, UserID(c), "ta_schedule_change_evidence", file.Filename, body); err != nil {
		return err
	}
	name, mime, body, err := support.ValidateFile(file.Filename, body)
	if err != nil {
		return supportError(err)
	}
	if mime != "application/pdf" {
		return fiber.NewError(400, "ต้องแนบไฟล์ PDF ตารางเรียนจากระบบ REG")
	}
	sum := sha256.Sum256(body)
	key, size, err := h.Svc.Storage.Save("support", name, bytes.NewReader(body))
	if err != nil {
		return err
	}
	evidence := support.Attachment{ID: uuid.New(), Filename: name, MIME: mime, Size: size, Key: key}
	out, used, err := h.Svc.Workload.CreateScheduleChange(ctx, UserID(c), in, evidence, hex.EncodeToString(sum[:]))
	if err != nil || !used {
		if cleanup := h.Svc.Storage.Delete(key); cleanup != nil {
			_ = h.Svc.Support.QueueOrphan(c.UserContext(), key)
		}
	}
	if err != nil {
		return supportError(err)
	}
	return c.Status(201).JSON(out)
}

func (h *ScheduleChangeHandler) ConfirmResubmission(c *fiber.Ctx) error {
	var in struct {
		TermID  uuid.UUID `json:"term_id"`
		ResetID uuid.UUID `json:"reset_id"`
	}
	if err := c.BodyParser(&in); err != nil {
		return fiber.ErrBadRequest
	}
	if err := h.Svc.Workload.ConfirmScheduleResubmission(c.UserContext(), UserID(c), in.TermID, in.ResetID); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}
