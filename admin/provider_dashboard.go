package admin

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func (h *Handler) registerResourceDashboardRoutes(api *gin.RouterGroup) {
	api.GET("/provider-resources", h.providerResources)
	api.PUT("/provider-resources", h.saveManagedProvider)
	api.GET("/provider-audit", h.providerAudit)
	api.GET("/provider-models/history", h.providerHistory)
	api.POST("/provider-models/diff", h.diffProviderModels)
	api.POST("/provider-models/approve", h.approveProviderModel)
	api.GET("/provider-prices", h.providerPrices)
	api.POST("/provider-prices/preview", h.previewProviderPrice)
	api.PUT("/provider-prices", h.saveProviderPrice)
	api.POST("/provider-routes/preview", h.previewProviderRoute)
}

// Reject unknown fields and trailing JSON. In particular, a preview can never
// be used as a generic upstream probe or accept opaque model payloads.
func readProviderBody(c *gin.Context, dst any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 256<<10))
	defer clear(body)
	if err != nil || !utf8.Valid(body) || !gjson.ValidBytes(body) {
		return false
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() || !uniqueProviderFields(root, 0) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	return d.Decode(dst) == nil
}

// encoding/json merges repeated objects and matches field names without
// case sensitivity. Refuse ambiguous confirmations and version fields.
func uniqueProviderFields(v gjson.Result, depth int) bool {
	if depth > 8 {
		return false
	}
	if !v.IsObject() && !v.IsArray() {
		return true
	}
	seen := map[string]bool{}
	ok := true
	v.ForEach(func(k, child gjson.Result) bool {
		if k.Exists() {
			// All keys in this contract are ASCII. encoding/json also folds
			// e.g. a long s onto S, unlike strings.ToLower.
			name := strings.ToLower(k.String())
			if strings.IndexFunc(k.String(), func(r rune) bool { return r > 127 }) >= 0 {
				ok = false
				return false
			}
			if seen[name] {
				ok = false
				return false
			}
			seen[name] = true
		}
		ok = uniqueProviderFields(child, depth+1)
		return ok
	})
	return ok
}

func providerPage(c *gin.Context) (int, int, bool) {
	page, err := strconv.Atoi(c.DefaultQuery("page", "1"))
	size, e := strconv.Atoi(c.DefaultQuery("page_size", "50"))
	if err != nil || e != nil || page < 1 || page > 1_000_000 || size < 1 || size > 100 {
		writeError(c, 400, "无效的分页参数")
		return 0, 0, false
	}
	return size, (page - 1) * size, true
}

type providerResourceView struct {
	database.ProviderResource
	database.ProviderHealth
	Subject string     `json:"subject,omitempty"`
	Unit    string     `json:"unit,omitempty"`
	Source  string     `json:"source"`
	Age     *int64     `json:"balance_age_s"`
	Expires *time.Time `json:"expires_at"`
	Balance *float64   `json:"balance"`
}

func (h *Handler) providerResources(c *gin.Context) {
	if !h.providerAdminEnabled(c) {
		return
	}
	limit, offset, ok := providerPage(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	list, total, err := h.db.ProviderResourcePage(ctx, c.Query("platform"), limit, offset)
	if err != nil {
		providerAdminError(c, err)
		return
	}
	now, err := h.db.QuotaPlanTime(ctx)
	if err != nil {
		providerAdminError(c, err)
		return
	}
	policy, err := h.db.GetQuotaPolicy(ctx)
	if err != nil {
		providerAdminError(c, err)
		return
	}
	health, err := h.db.ProviderHealthPage(ctx, list, now)
	if err != nil {
		providerAdminError(c, err)
		return
	}
	result := make([]providerResourceView, 0, len(list))
	balances := map[[2]string]database.QuotaBalance{}
	for _, r := range list {
		v := providerResourceView{ProviderResource: r, ProviderHealth: health[r.AccountID], Source: "catalog", Unit: auth.ProviderCurrency(r)}
		ref := database.QuotaRef{AccountID: r.AccountID, Source: "provider", Platform: r.Platform, Product: r.Product, BillingScope: r.BillingScope}
		if r.Platform == "codex" {
			ref = auth.QuotaAccountRef(h.store.FindByID(r.AccountID))
		}
		b, e := auth.AdmissionBinding(ctx, h.db, ref, now)
		if e != nil && !errors.Is(e, sql.ErrNoRows) && !errors.Is(e, auth.ErrQuotaUnmapped) {
			providerAdminError(c, e)
			return
		}
		if e == nil {
			v.Subject = b.Subject
			if !b.ValidUntil.IsZero() {
				expiry := b.ValidUntil.UTC()
				v.Expires = &expiry
			}
			if v.Unit != "" {
				index := [2]string{b.Subject, v.Unit}
				balance, seen := balances[index]
				if !seen {
					balance, e = h.db.ProviderLatestBalance(ctx, b.Subject, v.Unit, now)
					if e != nil && !errors.Is(e, sql.ErrNoRows) {
						providerAdminError(c, e)
						return
					}
					balances[index] = balance
				}
				if !balance.At.IsZero() {
					age := int64(now.Sub(balance.At) / time.Second)
					v.Age = &age
					if !balance.ExpiresAt.IsZero() && (v.Expires == nil || balance.ExpiresAt.Before(*v.Expires)) {
						expiry := balance.ExpiresAt.UTC()
						v.Expires = &expiry
					}
					if balance.Source == "provider" {
						v.Source = "provider"
					} else {
						v.Source = "unknown"
					}
					if balance.Scale > 0 && balance.LiveAt(now, 5*time.Minute) {
						amount := float64(*balance.Balance) / float64(balance.Scale)
						v.Balance = &amount
					}
				}
			}
		}
		result = append(result, v)
	}
	c.JSON(200, gin.H{"resources": result, "total": total, "policy_version": policy.Version})
}

func (h *Handler) saveManagedProvider(c *gin.Context) {
	if !h.providerAdminEnabled(c) {
		return
	}
	var req struct {
		Provider  database.ProviderResource `json:"provider"`
		APIKey    string                    `json:"api_key"`
		Confirmed bool                      `json:"confirmed"`
	}
	if !readProviderBody(c, &req) || !req.Confirmed {
		writeError(c, 400, "请明确确认资源变更")
		return
	}
	var id int64
	if req.Provider.Version != 0 {
		id = req.Provider.AccountID
	}
	h.saveProviderAccount(c, addOpenAIResponsesAccountReq{APIKey: req.APIKey, Provider: &req.Provider}, id)
}

func (h *Handler) providerAudit(c *gin.Context) {
	if !h.providerAdminEnabled(c) {
		return
	}
	limit, offset, ok := providerPage(c)
	if !ok {
		return
	}
	events, total, err := h.db.ProviderAudit(c.Request.Context(), limit, offset)
	if err != nil {
		providerAdminError(c, err)
		return
	}
	c.JSON(200, gin.H{"events": events, "total": total})
}
func (h *Handler) providerHistory(c *gin.Context) {
	if !h.providerAdminEnabled(c) {
		return
	}
	limit, offset, ok := providerPage(c)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(c.Query("account_id"), 10, 64)
	if err != nil || id < 1 {
		writeError(c, 400, "无效的账号 ID")
		return
	}
	list, total, err := h.db.ProviderModelHistory(c.Request.Context(), id, limit, offset)
	if err != nil {
		providerAdminError(c, err)
		return
	}
	c.JSON(200, gin.H{"history": list, "total": total})
}

func (h *Handler) diffProviderModels(c *gin.Context)   { h.reviewProviderModels(c, false) }
func (h *Handler) approveProviderModel(c *gin.Context) { h.reviewProviderModels(c, true) }

func (h *Handler) reviewProviderModels(c *gin.Context, approve bool) {
	if !h.providerAdminEnabled(c) {
		return
	}
	var q struct {
		AccountID int64                    `json:"account_id"`
		Version   int64                    `json:"expected_version"`
		Model     string                   `json:"model"`
		Models    []database.ProviderModel `json:"models"`
		Confirmed bool                     `json:"confirmed"`
	}
	if !readProviderBody(c, &q) || q.AccountID <= 0 || q.Version <= 0 || q.Models == nil || approve && (q.Model == "" || !q.Confirmed) {
		writeError(c, 400, "模型变更参数无效")
		return
	}
	ctx := c.Request.Context()
	p, err := h.db.ProviderResource(ctx, q.AccountID)
	if err != nil {
		providerAdminError(c, err)
		return
	}
	if q.Version != p.Version {
		providerAdminError(c, database.ErrProviderConflict)
		return
	}
	proposed := p
	proposed.Models = q.Models
	if auth.ValidateResource(proposed) != nil {
		writeError(c, 400, "模型或能力声明无效")
		return
	}
	changes, err := h.db.ProviderModelDiff(ctx, p, q.Models)
	if err != nil {
		providerAdminError(c, err)
		return
	}
	if !approve {
		c.JSON(200, gin.H{"changes": changes})
		return
	}
	if !slices.ContainsFunc(changes, func(d database.ProviderModelChange) bool { return d.Model == q.Model }) {
		writeError(c, 400, "指定模型没有待审批变更")
		return
	}
	// Apply just the reviewed delta. A full catalog replace would approve
	// unrelated additions or removals in the same submitted document.
	p.Models = slices.DeleteFunc(p.Models, func(m database.ProviderModel) bool { return m.Model == q.Model })
	for _, m := range q.Models {
		if m.Model == q.Model {
			p.Models = append(p.Models, m)
		}
	}
	if auth.ValidateResource(p) != nil {
		writeError(c, 400, "审批后至少保留一个模型")
		return
	}
	saved, err := h.db.SaveProviderResource(ctx, p, "")
	if err != nil {
		providerAdminError(c, err)
		return
	}
	c.JSON(200, gin.H{"provider": saved})
}

func (h *Handler) providerPrices(c *gin.Context) {
	if !h.providerAdminEnabled(c) {
		return
	}
	limit, offset, ok := providerPage(c)
	if !ok {
		return
	}
	filters := database.ProviderPrice{Platform: c.Query("platform"), Product: c.Query("product"), Model: c.Query("model"), Unit: c.Query("unit")}
	prices, total, err := h.db.ProviderPrices(c.Request.Context(), filters, limit, offset)
	if err != nil {
		providerAdminError(c, err)
		return
	}
	c.JSON(200, gin.H{"prices": prices, "total": total})
}

func (h *Handler) saveProviderPrice(c *gin.Context) {
	if !h.providerAdminEnabled(c) {
		return
	}
	var q struct {
		Price     database.ProviderPrice `json:"price"`
		Confirmed bool                   `json:"confirmed"`
	}
	if !readProviderBody(c, &q) || !q.Confirmed {
		writeError(c, 400, "请明确确认价卡版本")
		return
	}
	if _, err := auth.ProviderPriceQuote(q.Price, 0, 0, 0); err != nil {
		writeError(c, 400, "价卡来源、精度、阶梯或生效区间无效")
		return
	}
	p, err := h.db.SaveProviderPrice(c.Request.Context(), q.Price)
	if err != nil {
		providerAdminError(c, err)
		return
	}
	c.JSON(200, gin.H{"price": p})
}

func (h *Handler) previewProviderPrice(c *gin.Context) {
	if !h.providerAdminEnabled(c) {
		return
	}
	var q struct {
		Price  database.ProviderPrice `json:"price"`
		Input  int64                  `json:"input_tokens"`
		Cached int64                  `json:"cached_tokens"`
		Output int64                  `json:"output_tokens"`
	}
	if !readProviderBody(c, &q) {
		writeError(c, 400, "价卡试算参数无效")
		return
	}
	bill, err := auth.ProviderPriceQuote(q.Price, q.Input, q.Cached, q.Output)
	if err != nil {
		writeError(c, 400, "价卡或用量无效")
		return
	}
	const maxExactJSON = 1<<53 - 1
	if bill.Amount > maxExactJSON {
		writeError(c, 400, "试算金额超出范围")
		return
	}
	prior, err := h.db.VerifiedProviderPrice(c.Request.Context(), q.Price, q.Price.ValidFrom, true)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		providerAdminError(c, err)
		return
	}
	var before, delta *int64
	if err == nil {
		// Compare at the new card's precision, preserving all integer products.
		v, e := auth.ProviderPriceQuote(prior, q.Input, q.Cached, q.Output)
		if e != nil {
			writeError(c, 400, "历史价卡无效")
			return
		}
		amount, ok := providerRescale(v.Amount, v.Scale, bill.Scale)
		if !ok || amount > maxExactJSON {
			writeError(c, 400, "试算金额超出范围")
			return
		}
		diff := bill.Amount - amount
		delta = &diff
		before = &amount
	}
	c.JSON(200, gin.H{"preview_only": true, "amount": bill.Amount, "tier": bill.Tier, "previous_amount": before, "delta": delta})
}

func providerRescale(amount, oldScale, newScale int64) (int64, bool) {
	n := new(big.Int).Mul(big.NewInt(amount), big.NewInt(newScale))
	n.Add(n, big.NewInt(oldScale/2)).Quo(n, big.NewInt(oldScale))
	return n.Int64(), n.IsInt64()
}

func (h *Handler) previewProviderRoute(c *gin.Context) {
	if !h.providerAdminEnabled(c) {
		return
	}
	var req struct {
		KeyID   int64              `json:"key_id"`
		Alias   string             `json:"alias"`
		Version int64              `json:"expected_version"`
		Policy  *int64             `json:"policy_version"`
		Needs   auth.ProviderNeeds `json:"capabilities"`
		Bucket  int                `json:"input_bucket"`
		Effort  string             `json:"effort"`
	}
	if !readProviderBody(c, &req) || req.Version <= 0 || req.Policy == nil || *req.Policy < 0 || req.KeyID <= 0 || !auth.ValidProviderAlias(req.Alias) ||
		!slices.Contains([]int{0, 1, 4, 16, 64, 256, 1024, 1025}, req.Bucket) || !slices.Contains([]string{"", "low", "medium", "high", "xhigh"}, req.Effort) ||
		req.Needs.Parallel && !req.Needs.Tools {
		writeError(c, 400, "预览只接受授权别名、版本、能力与成本分组")
		return
	}
	result, err := h.store.PreviewProviderRoute(c.Request.Context(), req.KeyID, req.Alias, c.ClientIP(), req.Version, *req.Policy, req.Needs, req.Bucket, req.Effort)
	if errors.Is(err, auth.ErrProviderDenied) {
		writeError(c, 404, "找不到授权路由")
		return
	}
	if err != nil {
		providerAdminError(c, err)
		return
	}
	c.JSON(200, result)
}
