package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
)

// setupChannelAuditTest creates an isolated test channel and registers cleanup
// for the channel, its abilities, and any manage-log rows written during the test.
func setupChannelAuditTest(t *testing.T, name string, weight uint, priority int64) *model.Channel {
	t.Helper()
	gin.SetMode(gin.TestMode)
	model.InitDB()
	model.InitLogDB()

	ch := &model.Channel{
		Name:     name,
		Type:     1,
		Key:      "sk-test",
		Group:    "default",
		Models:   "gpt-4",
		Status:   model.ChannelStatusEnabled,
		Weight:   &weight,
		Priority: &priority,
		Config:   `{"api_format":"chat_completion"}`,
	}
	require.NoError(t, ch.Insert())
	t.Cleanup(func() {
		model.LOG_DB.Exec("DELETE FROM logs WHERE type = ? AND channel_id = ?", model.LogTypeManage, ch.Id)
		model.DB.Exec("DELETE FROM abilities WHERE channel_id = ?", ch.Id)
		model.DB.Exec("DELETE FROM channels WHERE id = ?", ch.Id)
	})
	return ch
}

func disableMemoryCache(t *testing.T) {
	t.Helper()
	originalMemoryCache := config.MemoryCacheEnabled
	config.MemoryCacheEnabled = false
	t.Cleanup(func() { config.MemoryCacheEnabled = originalMemoryCache })
}

// TestUpdateChannelStatusOnlyWritesAuditLog verifies that a manual status
// toggle writes one manage-log entry carrying the channel id and the
// previous/new status labels.
func TestUpdateChannelStatusOnlyWritesAuditLog(t *testing.T) {
	disableMemoryCache(t)
	ch := setupChannelAuditTest(t, "test-channel-audit-status", 8, 1)

	router := gin.New()
	router.PUT("/api/channel/", UpdateChannel)

	payload := map[string]any{"id": ch.Id, "status": model.ChannelStatusManuallyDisabled}
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPut, "/api/channel/?status_only=1", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("type = ? AND channel_id = ?", model.LogTypeManage, ch.Id).Find(&logs).Error)
	require.Len(t, logs, 1)
	require.Contains(t, logs[0].Content, "Field status changed from enabled to manually_disabled")
}

// TestUpdateChannelFullUpdateAuditsSchedulingDiff verifies that a full channel
// update records one audit entry per scheduling-relevant change (weight and
// priority here) and nothing when those fields are unchanged.
func TestUpdateChannelFullUpdateAuditsSchedulingDiff(t *testing.T) {
	disableMemoryCache(t)
	ch := setupChannelAuditTest(t, "test-channel-audit-diff", 8, 1)

	router := gin.New()
	router.PUT("/api/channel/", UpdateChannel)

	weight := uint(4)
	priority := int64(2)
	payload := map[string]any{
		"id":       ch.Id,
		"name":     ch.Name,
		"type":     ch.Type,
		"models":   ch.Models,
		"group":    ch.Group,
		"config":   ch.Config,
		"status":   ch.Status,
		"weight":   weight,
		"priority": priority,
	}
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPut, "/api/channel/", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("type = ? AND channel_id = ?", model.LogTypeManage, ch.Id).Order("id").Find(&logs).Error)
	require.Len(t, logs, 2)
	joined := logs[0].Content + "\n" + logs[1].Content
	require.Contains(t, joined, "Field weight changed from 8 to 4")
	require.Contains(t, joined, "Field priority changed from 1 to 2")
	for _, entry := range logs {
		require.Contains(t, entry.Content, "channel updated")
	}

	// A second update that changes nothing scheduling-relevant must not add entries.
	body, err = json.Marshal(payload)
	require.NoError(t, err)
	req, err = http.NewRequest(http.MethodPut, "/api/channel/", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	logs = nil
	require.NoError(t, model.LOG_DB.Where("type = ? AND channel_id = ?", model.LogTypeManage, ch.Id).Order("id").Find(&logs).Error)
	require.Len(t, logs, 2, "unchanged scheduling fields should not produce new audit entries")
}
