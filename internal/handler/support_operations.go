package handler

import (
	"github.com/gofiber/fiber/v2"
	"strconv"
	"ta-payment-back/internal/support"
)

func (h *SupportHandler) Cases(c *fiber.Ctx) error {
	v, e := h.Svc.Support.TicketPage(c.UserContext(), UserID(c), support.TicketQuery{Desk: c.Query("desk") == "1", Search: c.Query("q"), Status: c.Query("status"), Category: c.Query("category"), Priority: c.Query("priority"), Owner: c.Query("owner"), Cursor: c.Query("cursor")})
	if e != nil {
		return supportError(e)
	}
	c.Set("Cache-Control", "private, no-store")
	return c.JSON(v)
}
func (h *SupportHandler) Case(c *fiber.Ctx) error {
	id, e := supportID(c)
	if e != nil {
		return e
	}
	v, e := h.Svc.Support.Case(c.UserContext(), UserID(c), id)
	if e != nil {
		return supportError(e)
	}
	c.Set("Cache-Control", "private, no-store")
	return c.JSON(v)
}
func (h *SupportHandler) SaveCase(c *fiber.Ctx) error {
	id, e := supportID(c)
	if e != nil {
		return e
	}
	var in support.CaseInput
	if c.BodyParser(&in) != nil {
		return fiber.ErrBadRequest
	}
	return supportError(h.Svc.Support.SaveCase(c.UserContext(), UserID(c), id, in))
}
func (h *SupportHandler) EligibleAgents(c *fiber.Ctx) error {
	v, e := h.Svc.Support.EligibleAgents(c.UserContext(), UserID(c))
	if e != nil {
		return supportError(e)
	}
	return c.JSON(v)
}
func (h *SupportHandler) Feedback(c *fiber.Ctx) error {
	id, e := supportID(c)
	if e != nil {
		return e
	}
	var in struct {
		Rating int    `json:"rating"`
		Body   string `json:"body"`
	}
	if c.BodyParser(&in) != nil {
		return fiber.ErrBadRequest
	}
	return supportError(h.Svc.Support.Feedback(c.UserContext(), UserID(c), id, in.Rating, in.Body))
}
func (h *SupportHandler) DraftFromCase(c *fiber.Ctx) error {
	id, e := supportID(c)
	if e != nil {
		return e
	}
	article, e := h.Svc.Support.DraftFromCase(c.UserContext(), UserID(c), id)
	if e != nil {
		return supportError(e)
	}
	return c.JSON(fiber.Map{"id": article})
}
func (h *SupportHandler) Incidents(c *fiber.Ctx) error {
	v, e := h.Svc.Support.Incidents(c.UserContext(), UserID(c))
	if e != nil {
		return supportError(e)
	}
	c.Set("Cache-Control", "private, no-store")
	return c.JSON(v)
}
func (h *SupportHandler) SaveIncident(c *fiber.Ctx) error {
	var in support.Incident
	if c.BodyParser(&in) != nil {
		return fiber.ErrBadRequest
	}
	id, e := h.Svc.Support.SaveIncident(c.UserContext(), UserID(c), in)
	if e != nil {
		return supportError(e)
	}
	return c.JSON(fiber.Map{"id": id})
}
func (h *SupportHandler) SupportReport(c *fiber.Ctx) error {
	days, e := strconv.Atoi(c.Query("days", "30"))
	if e != nil {
		return fiber.ErrBadRequest
	}
	v, e := h.Svc.Support.Report(c.UserContext(), UserID(c), days)
	if e != nil {
		return supportError(e)
	}
	c.Set("Cache-Control", "private, no-store")
	return c.JSON(v)
}
