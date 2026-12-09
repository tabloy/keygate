package handler

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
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
	// The ledger keeps hashes, so a device is found by the identifier its
	// app sends, hashed the same way.
	hash := ""
	if raw := c.Query("identifier"); strings.TrimSpace(raw) != "" {
		id, ok := cleanIdentifier(c, raw) // as activation reads it
		if !ok {
			return
		}
		hash = store.TrialDeviceHash(c.Param("id"), id)
	}
	claims, total, err := h.Store.ListTrialClaims(c.Request.Context(), c.Param("id"), hash, page)
	if err != nil {
		response.Internal(c, err)
		return
	}
	listOK(c, "claims", claims, total, page)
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
	h.Store.Audit(c, &model.AuditLog{
		Entity: "product", EntityID: c.Param("id"), Action: "trial_claim_reset",
		ActorType: "admin", ActorID: actor,
		Changes: map[string]any{"claim_id": c.Param("claim_id")},
	})
	response.OK(c, gin.H{"reset": true})
}
