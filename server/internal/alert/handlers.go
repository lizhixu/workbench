package alert

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"watchman/server/internal/auth"
)

// Handlers bundles the alert REST endpoints.
type Handlers struct {
	store *Store
}

// NewHandlers creates alert Handlers.
func NewHandlers(store *Store) *Handlers {
	return &Handlers{store: store}
}

// Register mounts alert routes. Reads stay on the authenticated group so a
// viewer can inspect alerts; every mutation requires at least operator, since
// rules, webhook targets and scenario subscriptions all change what the
// control plane emits and where it sends it.
func (h *Handlers) Register(readRG, writeRG *gin.RouterGroup) {
	readRG.GET("/alerts/rules", h.listRules)
	writeRG.POST("/alerts/rules", h.createRule)
	writeRG.PUT("/alerts/rules/:id", h.updateRule)
	writeRG.DELETE("/alerts/rules/:id", h.deleteRule)
	readRG.GET("/alerts/events", h.listEvents)
	writeRG.POST("/alerts/events/ack-all", h.ackAllEvents)
	writeRG.POST("/alerts/events/:id/ack", h.ackEvent)
	writeRG.DELETE("/alerts/events/:id", h.deleteEvent)
	writeRG.DELETE("/alerts/events", h.clearEvents)
	readRG.GET("/alerts/webhook", h.getWebhook)
	writeRG.PUT("/alerts/webhook", h.setWebhook)
	writeRG.POST("/alerts/webhook/test", h.testWebhook)
	readRG.GET("/alerts/scenarios", h.listScenarios)
	writeRG.PUT("/alerts/scenarios", h.updateScenarios)
}

func (h *Handlers) listRules(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"data": h.store.ListRules()})
}

func validateRule(r *Rule) error {
	switch r.Type {
	case RuleProbeLatencyHigh:
		if r.Threshold <= 0 {
			return fmt.Errorf("延迟阈值必须大于 0 ms")
		}
	case RuleProbeLossHigh:
		if r.Threshold <= 0 || r.Threshold > 100 {
			return fmt.Errorf("丢包率阈值须在 1~100%% 之间")
		}
	}
	return nil
}

func (h *Handlers) createRule(c *gin.Context) {
	var r Rule
	if err := c.ShouldBindJSON(&r); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := validateRule(&r); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	r.ID = "" // server-generated
	if err := h.store.CreateRule(&r); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": r})
}

func (h *Handlers) updateRule(c *gin.Context) {
	var r Rule
	if err := c.ShouldBindJSON(&r); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := validateRule(&r); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	r.ID = c.Param("id")
	if err := h.store.UpdateRule(&r); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": r})
}

func (h *Handlers) deleteRule(c *gin.Context) {
	if err := h.store.DeleteRule(c.Param("id")); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handlers) listEvents(c *gin.Context) {
	events := h.store.ListEvents(200)
	cat := strings.TrimSpace(c.Query("category"))
	sev := strings.TrimSpace(c.Query("severity"))
	st := strings.TrimSpace(c.Query("status"))
	if cat == "" && sev == "" && st == "" {
		c.JSON(http.StatusOK, gin.H{"data": events})
		return
	}
	filtered := make([]*Event, 0, len(events))
	for _, e := range events {
		if cat != "" && string(InferCategory(e)) != cat {
			continue
		}
		if sev != "" && string(e.Severity) != sev {
			continue
		}
		if st == "unread" && e.Resolved {
			continue
		}
		if st == "resolved" && !e.Resolved {
			continue
		}
		filtered = append(filtered, e)
	}
	c.JSON(http.StatusOK, gin.H{"data": filtered})
}

func (h *Handlers) ackEvent(c *gin.Context) {
	if err := h.store.AckEvent(c.Param("id")); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handlers) ackAllEvents(c *gin.Context) {
	if err := h.store.AckAllEvents(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handlers) deleteEvent(c *gin.Context) {
	if err := h.store.DeleteEvent(c.Param("id")); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handlers) clearEvents(c *gin.Context) {
	resolvedOnly := c.Query("resolved_only") == "true"
	if err := h.store.ClearEvents(resolvedOnly); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handlers) getWebhook(c *gin.Context) {
	w := h.store.GetWebhook()
	if w.Secret != "" {
		w.Secret = "********"
	}
	// Webhook URLs embed bearer-equivalent tokens (DingTalk access_token,
	// WeCom key, Feishu hook path). Only roles that may edit the target see
	// it in full; viewers get the host plus a masked path/query.
	if r := auth.RoleOf(c); r != auth.RoleAdmin && r != auth.RoleOperator {
		w.URL = MaskWebhookURL(w.URL)
		w.Secret = ""
	}
	c.JSON(http.StatusOK, gin.H{"data": w})
}

// MaskWebhookURL keeps scheme+host and replaces the path and query with a
// mask, since either may carry the receiver's token.
func MaskWebhookURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "********"
	}
	out := u.Scheme + "://" + u.Host
	if u.Path != "" && u.Path != "/" {
		out += "/********"
	}
	if u.RawQuery != "" {
		out += "?********"
	}
	return out
}

func (h *Handlers) setWebhook(c *gin.Context) {
	var w WebhookConfig
	if err := c.ShouldBindJSON(&w); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	switch w.MinSeverity {
	case "", SeverityInfo, SeverityWarning, SeverityCritical:
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "最低推送级别必须是 info、warning 或 critical"})
		return
	}
	// If the secret is the mask, preserve the existing one.
	if w.Secret == "********" {
		existing := h.store.GetWebhook()
		w.Secret = existing.Secret
	}
	if err := h.store.SetWebhook(w); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handlers) testWebhook(c *gin.Context) {
	var body struct {
		URL    string `json:"url"`
		Secret string `json:"secret"`
	}
	_ = c.ShouldBindJSON(&body)

	cfg := h.store.GetWebhook()
	if strings.TrimSpace(body.URL) != "" {
		cfg.URL = strings.TrimSpace(body.URL)
	}
	if body.Secret != "" && body.Secret != "********" {
		cfg.Secret = strings.TrimSpace(body.Secret)
	}
	cfg.Enabled = true // override for testing

	if cfg.URL == "" {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "Webhook URL 不能为空"})
		return
	}

	testEvent := &Event{
		ID:               "test-" + fmt.Sprintf("%d", time.Now().UnixNano()),
		RuleID:           "__test__",
		RuleName:         "Webhook 连通性测试",
		Severity:         SeverityInfo,
		HostID:           "control-server",
		Hostname:         "watchman-console",
		Message:          "这是一条来自自研云堡垒机 Watchman 的自动化告警 Webhook 连通性测试消息。配置有效，告警分发机制正常！",
		FiredAt:          time.Now(),
		AIInterpretation: "测试消息发送成功，目标告警通道响应正常，生产告警触发时将自动流转至该地址。",
	}

	start := time.Now()
	ctx, cancel := context.WithTimeout(c.Request.Context(), 12*time.Second)
	defer cancel()

	statusCode, respBody, err := SendWebhook(ctx, cfg, testEvent)
	durationMs := time.Since(start).Milliseconds()

	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"ok":          false,
			"platform":    string(DetectPlatform(cfg.URL)),
			"status_code": statusCode,
			"duration_ms": durationMs,
			"error":       err.Error(),
			"response":    respBody,
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"ok":          true,
		"platform":    string(DetectPlatform(cfg.URL)),
		"status_code": statusCode,
		"duration_ms": durationMs,
		"message":     "Webhook 推送成功",
		"response":    respBody,
	})
}

func (h *Handlers) listScenarios(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"data": h.store.ListScenarios()})
}

func (h *Handlers) updateScenarios(c *gin.Context) {
	var body struct {
		Scenarios map[string]ScenarioPref `json:"scenarios"`
		Reset     bool                    `json:"reset"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := h.store.UpdateScenarios(body.Reset, body.Scenarios); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "data": h.store.ListScenarios()})
}
