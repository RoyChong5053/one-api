package model

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRecordManageLogWithChannel verifies that channel audit entries persist
// the channel id alongside the manage-log content, so scheduling changes are
// attributable and filterable from the log UI.
func TestRecordManageLogWithChannel(t *testing.T) {
	setupTestDatabase(t)

	cleanup := func() {
		LOG_DB.Exec("DELETE FROM logs WHERE content LIKE '%test-channel-audit%'")
	}
	cleanup()
	t.Cleanup(cleanup)

	RecordManageLogWithChannel(context.Background(), 0, 4242, "status", "enabled", "auto_disabled", "test-channel-audit")

	var rows []Log
	require.NoError(t, LOG_DB.Where("content LIKE ?", "%test-channel-audit%").Find(&rows).Error)
	require.Len(t, rows, 1)
	require.Equal(t, LogTypeManage, rows[0].Type)
	require.Equal(t, 4242, rows[0].ChannelId)
	require.Contains(t, rows[0].Content, "Field status changed from enabled to auto_disabled")
	require.Contains(t, rows[0].Content, "test-channel-audit")
}

// TestAttachChannelNames verifies batched channel-name enrichment: known
// channels resolve their name (including duplicates in one batch), unknown or
// absent channel ids keep an empty name, and no query is needed for empty input.
func TestAttachChannelNames(t *testing.T) {
	setupTestDatabase(t)

	const tag = "test-attach-channel"
	chA := Channel{Name: tag + "-a", Type: 50, Group: "default", Models: "test-model"}
	chB := Channel{Name: tag + "-b", Type: 50, Group: "default", Models: "test-model"}
	require.NoError(t, DB.Create(&chA).Error)
	require.NoError(t, DB.Create(&chB).Error)
	t.Cleanup(func() {
		DB.Exec("DELETE FROM channels WHERE name LIKE ?", tag+"%")
	})

	logs := []*Log{
		{ChannelId: chA.Id},
		{ChannelId: chB.Id},
		{ChannelId: chA.Id},
		{ChannelId: 999999},
		{ChannelId: 0},
	}
	AttachChannelNames(logs)

	require.Equal(t, chA.Name, logs[0].ChannelName)
	require.Equal(t, chB.Name, logs[1].ChannelName)
	require.Equal(t, chA.Name, logs[2].ChannelName)
	require.Equal(t, "", logs[3].ChannelName, "unknown channel should keep empty name")
	require.Equal(t, "", logs[4].ChannelName, "log without channel should keep empty name")
}

// TestAttachChannelNamesEdgeCases covers nil input and nil/zero entries,
// which must be no-ops rather than panics.
func TestAttachChannelNamesEdgeCases(t *testing.T) {
	AttachChannelNames(nil)
	AttachChannelNames([]*Log{nil, {}})
}

func TestChannelStatusName(t *testing.T) {
	require.Equal(t, "enabled", ChannelStatusName(ChannelStatusEnabled))
	require.Equal(t, "manually_disabled", ChannelStatusName(ChannelStatusManuallyDisabled))
	require.Equal(t, "auto_disabled", ChannelStatusName(ChannelStatusAutoDisabled))
	require.Equal(t, "unknown(7)", ChannelStatusName(7))
}
