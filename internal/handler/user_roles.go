package handler

import (
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"ta-payment-back/internal/service"
)

func (h *UserHandler) RoleChangeContext(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(400, "invalid id")
	}
	out, err := h.Svc.Users.RoleChangeContext(c.Context(), UserID(c), id)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *UserHandler) ChangeRoles(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(400, "invalid id")
	}
	var in service.ChangeUserRolesInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	out, err := h.Svc.Users.ChangeRoles(c.Context(), UserID(c), id, in)
	if err != nil {
		return err
	}
	return c.JSON(out)
}
