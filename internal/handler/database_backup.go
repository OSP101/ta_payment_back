package handler

import (
	"context"
	"io"
	"time"

	"github.com/gofiber/fiber/v2"
	"ta-payment-back/internal/service"
)

type DatabaseBackupHandler struct{ Svc *service.Container }

func (h *DatabaseBackupHandler) Status(c *fiber.Ctx) error {
	var canRestore bool
	if err := h.Svc.Pool.QueryRow(c.Context(), `SELECT has_parameter_privilege(current_user,'session_replication_role','SET')`).Scan(&canRestore); err != nil {
		return err
	}
	c.Set("Cache-Control", "no-store")
	avEnabled := h.Svc.AV != nil && h.Svc.AV.Enabled()
	return c.JSON(fiber.Map{"mail_enabled": h.Svc.Mailer.Enabled() && !h.Svc.Cfg.IsDemoSlot, "restore_enabled": canRestore && avEnabled && !h.Svc.Cfg.IsDemoSlot, "antivirus_enabled": avEnabled, "max_zip_bytes": service.BackupMaxZipBytes, "log_days": 3})
}

func backupUpload(c *fiber.Ctx) ([]byte, error) {
	f, err := c.FormFile("file")
	if err != nil {
		return nil, service.Invalid("กรุณาเลือกไฟล์ ZIP สำรองข้อมูล")
	}
	if f.Size <= 0 || f.Size > service.BackupMaxZipBytes {
		return nil, service.Invalid("ไฟล์ ZIP ต้องมีขนาดไม่เกิน 18 MiB")
	}
	r, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, service.BackupMaxZipBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > service.BackupMaxZipBytes {
		return nil, service.Invalid("ไฟล์ ZIP ต้องมีขนาดไม่เกิน 18 MiB")
	}
	return b, nil
}

func (h *DatabaseBackupHandler) Export(c *fiber.Ctx) error {
	var in struct {
		Code string `json:"code"`
	}
	if err := Bind(c, &in); err != nil {
		return err
	}
	if len(in.Code) != 6 {
		return service.Invalid("กรุณากรอกรหัส TOTP 6 หลักของคุณ")
	}
	ctx, cancel := context.WithTimeout(c.Context(), 50*time.Second)
	defer cancel()
	m, err := h.Svc.DatabaseBackup.Export(ctx, UserID(c), in.Code, c.IP(), c.Get("User-Agent"))
	if err != nil {
		return err
	}
	c.Set("Cache-Control", "no-store")
	return c.JSON(fiber.Map{"metadata": m, "sent_to": m.CreatorEmail})
}

func (h *DatabaseBackupHandler) Preview(c *fiber.Ctx) error {
	b, err := backupUpload(c)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.Context(), 50*time.Second)
	defer cancel()
	m, err := h.Svc.DatabaseBackup.Preview(ctx, UserID(c), b)
	if err != nil {
		return err
	}
	c.Set("Cache-Control", "no-store")
	return c.JSON(fiber.Map{"metadata": m, "zip_bytes": len(b)})
}

func (h *DatabaseBackupHandler) Restore(c *fiber.Ctx) error {
	password, code, id := c.FormValue("password"), c.FormValue("code"), c.FormValue("backup_id")
	if len(password) < 1 || len(password) > 256 || len(code) != 6 || len(id) != 36 {
		return service.Invalid("กรุณาระบุรหัส ZIP และ TOTP เพื่อยืนยันการกู้คืน")
	}
	b, err := backupUpload(c)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.Context(), 50*time.Second)
	defer cancel()
	m, err := h.Svc.DatabaseBackup.Restore(ctx, UserID(c), b, password, code, id, c.IP(), c.Get("User-Agent"))
	if err != nil {
		return err
	}
	c.Set("Cache-Control", "no-store")
	return c.JSON(fiber.Map{"ok": true, "safety_backup_id": m.ID, "sent_to": m.CreatorEmail, "requires_login": true})
}
