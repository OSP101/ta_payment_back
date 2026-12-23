package handler

import (
	"github.com/gofiber/fiber/v2"
	"strconv"
	"ta-payment-back/internal/service"
)

type CourseCodePolicyHandler struct{ Svc *service.Container }

func (h *CourseCodePolicyHandler) Get(c *fiber.Ctx) error {
	p, e := h.Svc.Teaching.CourseCodePolicy(c.Context())
	if e != nil {
		return e
	}
	c.Set("Cache-Control", "private, no-store")
	return c.JSON(p)
}
func (h *CourseCodePolicyHandler) Update(c *fiber.Ctx) error {
	var in service.CourseCodePolicyUpdate
	if e := Bind(c, &in); e != nil {
		return e
	}
	p, e := h.Svc.Teaching.UpdateCourseCodePolicy(c.Context(), UserID(c), in)
	if e != nil {
		return e
	}
	return c.JSON(p)
}
func (h *CourseCodePolicyHandler) History(c *fiber.Ctx) error {
	offset, e := strconv.Atoi(c.Query("offset", "0"))
	if e != nil || offset < 0 || offset > 1000000 {
		return service.Invalid("หน้าประวัติไม่ถูกต้อง")
	}
	items, e := h.Svc.Teaching.CourseCodePolicyHistory(c.Context(), offset)
	if e != nil {
		return e
	}
	more := len(items) > 20
	if more {
		items = items[:20]
	}
	return c.JSON(fiber.Map{"items": items, "has_more": more})
}
