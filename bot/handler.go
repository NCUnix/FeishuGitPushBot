package bot

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/gin-gonic/gin"
	gojson "github.com/goccy/go-json"
	"github.com/google/go-github/v84/github"
	"log/slog"
	"strconv"
	"strings"
)

func GithubHandler(c *gin.Context) {
	deliveryID, eventType := c.GetHeader("X-GitHub-Delivery"), github.WebHookType(c.Request)
	hookID := c.GetHeader("X-GitHub-Hook-ID")
	slog.Info("Webhook received", "delivery_id", deliveryID, "event_type", eventType, "hook_id", hookID)
	payload, err := github.ValidatePayload(c.Request, []byte(strings.TrimSpace(C.Github.Key)))
	if err != nil {
		slog.Error("Signature verification failed", "delivery_id", deliveryID, "error", err)
		c.AbortWithStatusJSON(400, gin.H{"code": 1, "msg": "signature verification failed"})
		return
	}
	if DB != nil && deliveryID != "" {
		if exists, err := DB.NewSelect().Model((*WebhookEvent)(nil)).Where("delivery_id = ?", deliveryID).Exists(c.Request.Context()); err == nil && exists {
			slog.Info("Duplicate webhook delivery, ignoring", "delivery_id", deliveryID)
			c.JSON(200, gin.H{"code": 0, "msg": "duplicate"})
			return
		}
	}
	event, err := parseWebhookPayload(eventType, payload)
	if err != nil {
		slog.Error("Failed to parse Webhook", "delivery_id", deliveryID, "error", err)
		c.AbortWithStatusJSON(400, gin.H{"code": 2, "msg": err.Error()})
		return
	}
	detail := ParseEvent(event, eventType)
	if detail.Skip {
		c.JSON(200, gin.H{"code": 0, "msg": "ignored"})
		return
	}
	var m map[string]any
	_ = json.Unmarshal(payload, &m)
	if DB != nil {
		hookIDInt := int64(0)
		_, _ = fmt.Sscanf(hookID, "%d", &hookIDInt)
		headSHA, ref := firstNonEmptyStr(ext(m, "head_commit", "id"), ext(m, "after"), ext(m, "workflow_run", "head_sha"), ext(m, "workflow_job", "head_sha"), ext(m, "check_run", "head_sha"), ext(m, "check_suite", "head_sha")), firstNonEmptyStr(ext(m, "ref"), ext(m, "workflow_run", "head_branch"))
		if _, err := DB.NewInsert().Model(&WebhookEvent{DeliveryID: deliveryID, EventType: eventType, HookID: hookIDInt, Payload: string(payload), Status: "pending", HeadSHA: headSHA, Ref: ref}).Exec(c.Request.Context()); err != nil {
			slog.Error("Failed to record Webhook event", "delivery_id", deliveryID, "error", err)
			c.AbortWithStatusJSON(500, gin.H{"code": 3, "msg": "failed to record event"})
			return
		}
		c.JSON(200, gin.H{"code": 0, "msg": "queued"})
		return
	}
	repo, repoURL, sender, senderURL := ext(m, "repository", "full_name"), ext(m, "repository", "html_url"), ext(m, "sender", "login"), ext(m, "sender", "html_url")
	if botSender, ok := configuredBotEventActor(m, sender); ok {
		slog.Info("Bot user event skipped", "sender", botSender, "event", eventType)
		c.JSON(200, gin.H{"code": 0, "msg": "ignored"})
		return
	}
	detail.RepoURL = repoURL
	card := BuildCard(c.Request.Context(), repo, sender, senderURL, ext(m, "sender", "avatar_url"), detail)
	if _, err := SendToChat("", card); err != nil {
		slog.Error("Fallback send failed", "repo", repo, "event", eventType, "error", err)
		c.AbortWithStatusJSON(500, gin.H{"code": 3, "msg": "failed to send message"})
		return
	}
	c.JSON(200, gin.H{"code": 0, "msg": "ok"})
}
func firstNonEmptyStr(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
func ext(m map[string]any, keys ...string) string {
	var cur any = m
	for _, k := range keys {
		cm, ok := cur.(map[string]any)
		cur = cm[k]
		if !ok || cur == nil {
			return ""
		}
	}
	switch v := cur.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', 0, 64)
	case int, int64, int32, uint64, uint:
		return fmt.Sprint(v)
	}
	return ""
}
func parseWebhookPayload(eventType string, payload []byte) (any, error) {
	if t := bytes.TrimSpace(payload); len(t) == 0 || t[0] != '{' {
		return parseWebhookPayloadStd(eventType, payload)
	}
	if v := github.EventForType(eventType); v != nil {
		if err := gojson.Unmarshal(payload, v); err == nil {
			return v, nil
		}
	}
	return parseWebhookPayloadStd(eventType, payload)
}
func parseWebhookPayloadStd(eventType string, payload []byte) (any, error) {
	event, err := github.ParseWebHook(eventType, payload)
	if eventType != "repository_advisory" || err == nil {
		return event, err
	}
	var m map[string]any
	uerr := json.Unmarshal(payload, &m)
	return pick(uerr == nil, m, nil), pick(uerr == nil, nil, uerr)
}
