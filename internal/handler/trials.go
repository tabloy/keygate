package handler

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/pkg/response"
)

func (h *LicenseHandler) StartTrial(c *gin.Context) {
	var req struct {
		PlanID     string `json:"plan_id" binding:"required"`
		Identifier string `json:"identifier" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || len(req.PlanID) > 128 || strings.TrimSpace(req.PlanID) == "" {
		response.BadRequest(c, "plan_id and identifier are required")
		return
	}
	id, ok := cleanIdentifier(c, req.Identifier)
	if !ok {
		return
	}
	result, err := h.svc.StartTrial(c.Request.Context(), strings.TrimSpace(req.PlanID), id, c.ClientIP())
	if err != nil {
		writeAppErr(c, err)
		return
	}
	response.OK(c, result)
}

func (h *AdminHandler) ListTrialClaims(c *gin.Context) {
	if !requireKeyProductScope(c, c.Param("id")) {
		return
	}
	page := listPage(c)
	claims, err := h.Store.ListTrialClaims(c.Request.Context(), c.Param("id"), page.Offset, page.Limit)
	if err != nil {
		response.Internal(c, err)
		return
	}
	response.OK(c, claims)
}

func (h *AdminHandler) ResetTrialClaim(c *gin.Context) {
	if !requireKeyProductScope(c, c.Param("id")) {
		return
	}
	actor := adminID(c)
	if v, ok := c.Get("api_key"); actor == "" && ok {
		if key, ok := v.(*model.APIKey); ok && key != nil {
			actor = "api_key:" + key.ID
		}
	}
	if actor == "" {
		response.Unauthorized(c, "an administrator identity is required")
		return
	}
	err := h.Store.ResetTrialClaim(c.Request.Context(), c.Param("id"), c.Param("claim_id"), actor)
	if errors.Is(err, sql.ErrNoRows) {
		response.NotFound(c, "current trial claim not found")
		return
	}
	if err != nil {
		response.Internal(c, err)
		return
	}
	response.OK(c, gin.H{"reset": true})
}
