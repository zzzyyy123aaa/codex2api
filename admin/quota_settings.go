package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
)

type quotaPolicyReq struct {
	SchedulerMode string          `json:"scheduler_mode"`
	Policy        json.RawMessage `json:"quota_policy"`
}

func quotaConfigError(c *gin.Context, err error) {
	var invalid *database.QuotaPolicyError
	switch {
	case errors.Is(err, database.ErrQuotaPolicyVersion):
		c.JSON(http.StatusConflict, gin.H{"error": "quota_policy_conflict", "field": "version", "reason": "version_conflict"})
	case errors.As(err, &invalid):
		c.JSON(http.StatusBadRequest, gin.H{"error": "quota_policy_invalid", "field": invalid.Field, "reason": invalid.Reason})
	default:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "quota_policy_unavailable"})
	}
}

func (h *Handler) GetQuotaPolicy(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
	defer cancel()
	settings, err := h.db.GetSchedulerRuntimeSettings(ctx)
	if err != nil {
		quotaConfigError(c, err)
		return
	}
	instances, err := h.db.QuotaInstances(ctx)
	if err != nil {
		quotaConfigError(c, err)
		return
	}
	mode, policy := h.store.QuotaPolicySnapshot()
	appliedVersion := policy.Version
	if settings == nil || settings.QuotaPolicy == nil || settings.QuotaPolicy.Version < appliedVersion {
		quotaConfigError(c, database.ErrQuotaInvalid)
		return
	}
	mode = settings.SchedulerMode
	if settings.QuotaPolicy.Version > 0 {
		policy = settings.QuotaPolicy.Clone()
	}
	if mode == "" {
		mode = "round_robin"
	}
	c.JSON(http.StatusOK, gin.H{"quota_policy": policy, "scheduler_mode": mode, "applied_version": appliedVersion, "instances": instances})
}

func (h *Handler) PutQuotaPolicy(c *gin.Context) {
	var req quotaPolicyReq
	if err := decodePolicyObject(http.MaxBytesReader(c.Writer, c.Request.Body, 256<<10), &req); err != nil {
		quotaConfigError(c, err)
		return
	}
	h.settingsUpdateMu.Lock()
	defer h.settingsUpdateMu.Unlock()
	h.commitPolicy(c, req)
}

// A complete replacement requires each exact JSON key once. The standard
// decoder alone accepts duplicate and case-folded keys, which would let a
// second version or guard override the value an administrator reviewed.
func decodePolicyObject(r io.Reader, dst any) error {
	obj := reflect.ValueOf(dst).Elem()
	allowed := make(map[string]int, obj.NumField())
	for i := 0; i < obj.NumField(); i++ {
		allowed[obj.Type().Field(i).Tag.Get("json")] = i
	}
	invalid := &database.QuotaPolicyError{Field: "quota_policy", Reason: "invalid"}
	d := json.NewDecoder(r)
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return invalid
	}
	for d.More() {
		tok, err := d.Token()
		name, ok := tok.(string)
		i, known := allowed[name]
		if err != nil || !ok || !known {
			return invalid
		}
		delete(allowed, name)
		var value json.RawMessage
		if d.Decode(&value) != nil || bytes.Equal(value, []byte("null")) || json.Unmarshal(value, obj.Field(i).Addr().Interface()) != nil {
			return &database.QuotaPolicyError{Field: name, Reason: "invalid"}
		}
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') || d.Decode(&struct{}{}) != io.EOF {
		return invalid
	}
	for i := 0; i < obj.NumField(); i++ {
		name := obj.Type().Field(i).Tag.Get("json")
		if _, missing := allowed[name]; missing {
			return &database.QuotaPolicyError{Field: name, Reason: "required"}
		}
	}
	return nil
}

func (h *Handler) commitPolicy(c *gin.Context, req quotaPolicyReq) {
	c.Header("Cache-Control", "no-store")
	var p database.QuotaPolicy
	if len(req.Policy) > 256<<10 {
		quotaConfigError(c, &database.QuotaPolicyError{Field: "quota_policy", Reason: "invalid"})
		return
	}
	if err := decodePolicyObject(bytes.NewReader(req.Policy), &p); err != nil {
		quotaConfigError(c, err)
		return
	}
	expected := 1
	if raw := strings.TrimSpace(os.Getenv("CODEX_QUOTA_INSTANCE_COUNT")); raw != "" && p.Mode == "enforce" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 1000 {
			quotaConfigError(c, &database.QuotaPolicyError{Field: "instances", Reason: "invalid"})
			return
		}
		expected = n
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()
	_, err := h.db.SaveQuotaPolicy(ctx, req.SchedulerMode, p, expected)
	if err != nil {
		quotaConfigError(c, err)
		return
	}
	// A client disconnect cannot roll back the committed revision. A missed
	// wake or failed local refresh is repaired by the independent reconciler.
	reload, done := context.WithTimeout(context.Background(), 3*time.Second)
	defer done()
	_ = h.store.ReloadQuotaPolicy(reload)
	h.GetQuotaPolicy(c)
}
