package handler

import (
	"errors"
	"github.com/jackc/pgx/v5"
	"io"
	"strconv"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/service"
)

func (h *ExportHandler) MonthlyPayoutPreview(c *fiber.Ctx) error {
	id, e := uuid.Parse(c.Params("id"))
	if e != nil {
		return service.Invalid("ภาคเรียนไม่ถูกต้อง")
	}
	result, e := h.Svc.Export.MonthlyPayoutReadiness(c.Context(), id, monthsParam(c))
	if e != nil {
		return e
	}
	c.Set("Cache-Control", "private, no-store")
	return c.JSON(result)
}
func (h *ExportHandler) MonthlyPayoutHistory(c *fiber.Ctx) error {
	id, e := uuid.Parse(c.Params("id"))
	if e != nil {
		return service.Invalid("ภาคเรียนไม่ถูกต้อง")
	}
	months := monthsParam(c)
	if len(months) != 1 {
		return service.Invalid("กรุณาเลือกเดือนที่จะดูประวัติหนึ่งเดือน")
	}
	offset, e := strconv.Atoi(c.Query("offset", "0"))
	if e != nil {
		return service.Invalid("หน้าประวัติไม่ถูกต้อง")
	}
	result, e := h.Svc.Export.MonthlyPayoutHistory(c.Context(), id, months[0], offset)
	if e != nil {
		return e
	}
	c.Set("Cache-Control", "private, no-store")
	return c.JSON(result)
}

// Re-download an explicitly chosen historical version, even if a later
// revision exists or its month was reopened. Never reprice or relock it.
func (h *ExportHandler) MonthlyPayoutDownload(c *fiber.Ctx) error {
	if c.Method() != fiber.MethodPost {
		return fiber.NewError(405, "ต้องเรียกด้วย POST เท่านั้น")
	}
	formats, e := service.ParseExportFormats(c.Query("formats"))
	if e != nil {
		return e
	}
	id, e := uuid.Parse(c.Params("id"))
	if e != nil {
		return service.Invalid("รหัสเอกสารไม่ถูกต้อง")
	}
	var term uuid.UUID
	var ym, key, name string
	var version int
	e = h.Svc.Pool.QueryRow(c.Context(), `SELECT term_id,year_month,version,file_path,file_name FROM monthly_payout_batches WHERE id=$1`, id).Scan(&term, &ym, &version, &key, &name)
	if e != nil {
		if errors.Is(e, pgx.ErrNoRows) {
			return service.ErrNotFound
		}
		return e
	}
	if key == "" {
		return service.NotFound("ไม่พบไฟล์ของเอกสารฉบับนี้")
	}
	r, e := h.Svc.Storage.Open(key)
	if e != nil {
		return service.NotFound("ไม่พบไฟล์ของเอกสารฉบับนี้")
	}
	defer r.Close()
	body, e := io.ReadAll(r)
	if e != nil {
		return e
	}
	body, e = service.FormatPayoutArchive(body, formats)
	if e != nil {
		return e
	}
	actor := UserID(c)
	var actorName string
	if e = h.Svc.Pool.QueryRow(c.Context(), `SELECT trim(first_name||' '||last_name) FROM users WHERE id=$1`, actor).Scan(&actorName); e != nil {
		return e
	}
	if e = h.Svc.Auditor.Log(c.Context(), audit.Entry{ActorID: &actor, Action: "export.month_reprint", Entity: "academic_term", EntityID: term.String(), After: map[string]any{"month": ym, "version": version, "batch_id": id, "formats": formats.Label(), "actor_name": actorName}}); e != nil {
		return e
	}
	c.Set("Cache-Control", "private, no-store")
	c.Set("Content-Type", "application/zip")
	c.Set("Content-Disposition", contentDisposition("attachment", formats.FileName(name)))
	return c.Send(body)
}
