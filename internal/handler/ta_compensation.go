package handler

import (
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

func (h *ExportHandler) MyCompensation(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("tcId"))
	if err != nil {
		return fiber.NewError(400, "invalid id")
	}
	out, err := h.Svc.Export.MyCompensation(c.Context(), UserID(c), id)
	if err != nil {
		return err
	}
	c.Set("Cache-Control", "private, no-store")
	return c.JSON(out)
}
