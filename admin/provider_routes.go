package admin

import (
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
)

func (h *Handler) providerAdminEnabled(c *gin.Context) bool {
	c.Header("Cache-Control", "private, no-store")
	if !h.store.ProviderPreviewEnabled() || h.db == nil {
		c.AbortWithStatus(http.StatusNotFound)
		return false
	}
	return true
}
func providerAdminError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, database.ErrProviderLabel):
		writeError(c, 400, "渠道标识无效")
	case errors.Is(err, database.ErrProviderConflict):
		writeError(c, 409, "资源或路由版本冲突，请重新读取")
	case errors.Is(err, sql.ErrNoRows):
		writeError(c, 404, "找不到渠道资源或授权主体")
	default:
		writeError(c, 500, "渠道目录不可用")
	}
}

// Nested provider data opts in explicitly. Never reinterpret legacy relays
// or forward any of their header, discovery or proxy overrides.
func (h *Handler) saveProviderAccount(c *gin.Context, req addOpenAIResponsesAccountReq, id int64) {
	if !h.providerAdminEnabled(c) {
		return
	}
	p := *req.Provider
	secret := strings.TrimSpace(req.APIKey)
	if id > 0 && p.AccountID == 0 {
		p.AccountID = id
	}
	if (id > 0 && (p.AccountID != id || p.Version < 1)) || (id == 0 && p.Version != 0) || auth.ValidateResource(p) != nil ||
		req.BaseURL != "" || req.ProxyURL != "" || req.BalanceQueryURL != "" || len(req.CustomHeaders) > 0 || len(req.Models) > 0 || req.ModelMapping != "" || req.ResponsesUpstreamTransport != nil || req.CodexPassthroughMode != nil || req.CodexClientMetadataMode != nil || req.ResponsesIdentityMode != nil || req.IgnoreDefaultTier != nil ||
		(p.Platform == "codex" && secret != "") || (p.Platform != "codex" && id == 0 && secret == "") || len(secret) > 8192 || strings.ContainsAny(secret, " \t\r\n") || strings.HasPrefix(secret, "enc:") {
		writeError(c, 400, "渠道参数、账号类型或模型能力无效")
		return
	}
	if p.Platform == "codex" {
		a := h.store.FindByID(p.AccountID)
		if a == nil || a.CodexCredential().Stamp.ID != p.AccountID {
			writeError(c, 400, "仅允许引用已有原生 Codex 账号")
			return
		}
	}
	// A submitted credential must never become a public label.
	if secret != "" {
		if strings.Contains(p.BillingScope, secret) {
			writeError(c, 400, "计费主体无效")
			return
		}
		for _, m := range p.Models {
			if strings.Contains(m.Model, secret) {
				writeError(c, 400, "模型标识无效")
				return
			}
		}
	}
	if p.Version > 0 {
		current, err := h.db.ProviderResource(c.Request.Context(), p.AccountID)
		if err != nil {
			providerAdminError(c, err)
			return
		}
		if current.Version != p.Version {
			providerAdminError(c, database.ErrProviderConflict)
			return
		}
		slices.SortFunc(p.Models, func(a, b database.ProviderModel) int { return strings.Compare(a.Model, b.Model) })
		if !slices.Equal(current.Models, p.Models) {
			writeError(c, 400, "模型变更需要逐项审批")
			return
		}
	}
	saved, err := h.db.SaveProviderResource(c.Request.Context(), p, secret)
	if err != nil {
		providerAdminError(c, err)
		return
	}
	c.JSON(200, gin.H{"id": saved.AccountID, "provider": saved})
}
func (h *Handler) providerModels(c *gin.Context, req fetchOpenAIResponsesModelsReq) {
	if !h.providerAdminEnabled(c) {
		return
	}
	if req.APIKey != "" || req.BaseURL != "" || req.ProxyURL != "" || len(req.CustomHeaders) != 0 || req.ResponsesIdentityMode != nil {
		writeError(c, 400, "静态目录不接受连接参数")
		return
	}
	p, err := h.db.ProviderResource(c.Request.Context(), req.AccountID)
	if err != nil {
		providerAdminError(c, err)
		return
	}
	c.JSON(200, gin.H{"models": p.Models, "version": p.Version, "source": "static"})
}
func (h *Handler) getProviderResource(c *gin.Context) {
	if !h.providerAdminEnabled(c) {
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(c, 400, "无效的账号 ID")
		return
	}
	p, err := h.db.ProviderResource(c.Request.Context(), id)
	if err != nil {
		providerAdminError(c, err)
		return
	}
	c.JSON(200, p)
}
func (h *Handler) getProviderRoutes(c *gin.Context) {
	if !h.providerAdminEnabled(c) {
		return
	}
	id, err := strconv.ParseInt(c.Query("key_id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(c, 400, "无效的授权主体")
		return
	}
	routes, err := h.db.ProviderRoutes(c.Request.Context(), id, c.Query("alias"))
	if err != nil {
		providerAdminError(c, err)
		return
	}
	c.JSON(200, gin.H{"routes": routes})
}
func (h *Handler) putProviderRoute(c *gin.Context) {
	if !h.providerAdminEnabled(c) {
		return
	}
	var r database.ProviderRoute
	if !readProviderBody(c, &r) || auth.ValidateProviderRoute(r) != nil {
		writeError(c, 400, "路由参数无效")
		return
	}
	ctx := c.Request.Context()
	if r.Enabled {
		for _, t := range r.Targets {
			p, err := h.db.ProviderResource(ctx, t.AccountID)
			if err != nil {
				providerAdminError(c, err)
				return
			}
			if p.Version != t.Version {
				providerAdminError(c, database.ErrProviderConflict)
				return
			}
			if auth.CheckProviderTarget(r, t, p) != nil {
				writeError(c, 400, "渠道、模型、地域或付费授权冲突")
				return
			}
		}
	}
	saved, err := h.db.SaveProviderRoute(ctx, r)
	if err != nil {
		providerAdminError(c, err)
		return
	}
	c.JSON(200, saved)
}
