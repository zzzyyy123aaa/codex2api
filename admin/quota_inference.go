package admin

import (
	"errors"
	"net/http"

	"github.com/codex2api/auth"
	"github.com/gin-gonic/gin"
)

// Direct management probes choose an account and call an upstream executor
// without a dispatch permit. Keep metadata, billing and OAuth requests active.
var errUnmeteredInference = errors.New("quota_paced 模式下已暂停未接入额度预留的管理端推理探测，未发送推理请求")

func (h *Handler) adminInferenceBlocked() bool {
	return h != nil && h.store.QuotaPaced()
}

// A queued key or a redirect is a new network attempt. The legacy review
// client has no quota permit, even after switching back to the old mode.
type adminReviewTransport struct {
	store *auth.Store
	epoch uint64
}

func (t adminReviewTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.epoch%2 != 0 || t.store.QuotaModeEpoch() != t.epoch {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, errUnmeteredInference
	}
	return http.DefaultTransport.RoundTrip(r)
}

func (h *Handler) rejectUnmeteredInference(c *gin.Context) bool {
	if !h.adminInferenceBlocked() {
		return false
	}
	writeError(c, http.StatusServiceUnavailable, errUnmeteredInference.Error())
	return true
}
