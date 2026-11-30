package handler

import (
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"ta-payment-back/internal/support"
)

func (h *SupportHandler) Articles(c *fiber.Ctx) error {
	page, err := h.Svc.Support.Articles(c.UserContext(), UserID(c), support.ArticleQuery{Search: c.Query("q"), Audience: c.Query("audience"), Cursor: c.Query("cursor"), Manage: c.Query("manage") == "1"})
	if err != nil {
		return supportError(err)
	}
	c.Set("Cache-Control", "private, no-store")
	return c.JSON(page)
}
func (h *SupportHandler) Article(c *fiber.Ctx) error {
	id, err := supportID(c)
	if err != nil {
		return err
	}
	a, err := h.Svc.Support.Article(c.UserContext(), UserID(c), id, c.Query("manage") == "1")
	if err != nil {
		return supportError(err)
	}
	c.Set("Cache-Control", "private, no-store")
	return c.JSON(a)
}
func (h *SupportHandler) SaveArticle(c *fiber.Ctx) error {
	if len(c.Body()) > 128<<10 {
		return fiber.ErrRequestEntityTooLarge
	}
	var in struct {
		Revision int                    `json:"revision"`
		Content  support.ArticleContent `json:"content"`
	}
	if err := c.BodyParser(&in); err != nil {
		return fiber.ErrBadRequest
	}
	id := uuid.Nil
	if c.Params("id") != "" {
		var err error
		id, err = supportID(c)
		if err != nil {
			return err
		}
	}
	a, err := h.Svc.Support.SaveArticle(c.UserContext(), UserID(c), id, in.Revision, in.Content)
	if err != nil {
		return supportError(err)
	}
	return c.JSON(a)
}
func (h *SupportHandler) ArticleState(c *fiber.Ctx) error {
	id, err := supportID(c)
	if err != nil {
		return err
	}
	var in struct {
		Revision int    `json:"revision"`
		Action   string `json:"action"`
	}
	if err = c.BodyParser(&in); err != nil {
		return fiber.ErrBadRequest
	}
	a, err := h.Svc.Support.ArticleState(c.UserContext(), UserID(c), id, in.Revision, in.Action)
	if err != nil {
		return supportError(err)
	}
	return c.JSON(a)
}
