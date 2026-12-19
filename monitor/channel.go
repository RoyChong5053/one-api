package monitor

import (
	"context"
	"fmt"

	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/common/message"
	"github.com/Laisky/one-api/model"
)

func notifyRootUser(subject string, content string) {
	if config.MessagePusherAddress != "" {
		err := message.SendMessage(subject, content, content)
		if err != nil {
			logger.Logger.Error("failed to send message", zap.Error(err))
		} else {
			return
		}
	}
	if config.RootUserEmail == "" {
		config.RootUserEmail = model.GetRootUserEmail()
	}
	err := message.SendEmail(subject, config.RootUserEmail, content)
	if err != nil {
		logger.Logger.Error("failed to send email", zap.String("email", config.RootUserEmail), zap.Error(err))
	}
}

// auditChannelStatusChange records a system-initiated channel status change as a
// manage-log entry (user 0 = system) before the status is applied, so automatic
// disable/recover events are traceable from the log UI.
func auditChannelStatusChange(channelId int, nextStatus int, note string) {
	previous := model.ChannelStatusUnknown
	if ch, err := model.GetChannelById(channelId, false); err == nil && ch != nil {
		previous = ch.Status
	}
	model.RecordManageLogWithChannel(context.Background(), 0, channelId, "status",
		model.ChannelStatusName(previous), model.ChannelStatusName(nextStatus), note)
}

// DisableChannel disable & notify
func DisableChannel(channelId int, channelName string, reason string) {
	auditChannelStatusChange(channelId, model.ChannelStatusAutoDisabled, reason)
	model.UpdateChannelStatusById(channelId, model.ChannelStatusAutoDisabled)
	logger.Logger.Info("channel has been disabled", zap.Int("id", channelId), zap.String("reason", reason))
	subject := fmt.Sprintf("Channel Status Change Reminder")
	content := message.EmailTemplate(
		subject,
		fmt.Sprintf(`
            <p>Hello!</p>
            <p>Channel “<strong>%s</strong>” (#%d) has been disabled.</p>
            <p>Reason for disabling:</p>
            <p style="background-color: #f8f8f8; padding: 10px; border-radius: 4px;">%s</p>
        `, channelName, channelId, reason),
	)
	notifyRootUser(subject, content)
}

// MetricDisableChannel disables a channel that has been failing persistently.
//
// Deprecated and no longer called: the success-rate store that used to drive it
// has been retired in favour of the model-layer health engine. It is kept so
// that anything referencing it still compiles.
func MetricDisableChannel(channelId int, successRate float64) {
	model.UpdateChannelStatusById(channelId, model.ChannelStatusAutoDisabled)
	logger.Logger.Info("channel has been disabled due to low success rate", zap.Int("id", channelId), zap.Float64("success_rate", successRate*100))
	subject := fmt.Sprintf("Channel Status Change Reminder")
	content := message.EmailTemplate(
		subject,
		fmt.Sprintf(`
            <p>Hello!</p>
            <p>Channel #%d has been automatically disabled by the system.</p>
            <p>Reason for disabling:</p>
            <p style="background-color: #f8f8f8; padding: 10px; border-radius: 4px;">In the last %d calls, the success rate of this channel was <strong>%.2f%%</strong>, which is below the system threshold of <strong>%.2f%%</strong>.</p>
        `, channelId, config.MetricQueueSize, successRate*100, config.MetricSuccessRateThreshold*100),
	)
	notifyRootUser(subject, content)
}

// EnableChannel enable & notify
func EnableChannel(channelId int, channelName string) {
	auditChannelStatusChange(channelId, model.ChannelStatusEnabled, "system auto-recovery")
	model.UpdateChannelStatusById(channelId, model.ChannelStatusEnabled)
	logger.Logger.Info("channel has been enabled", zap.Int("id", channelId))
	subject := fmt.Sprintf("Channel Status Change Reminder")
	content := message.EmailTemplate(
		subject,
		fmt.Sprintf(`
            <p>Hello!</p>
            <p>Channel “<strong>%s</strong>” (#%d) has been re-enabled.</p>
            <p>You can now continue using this channel.</p>
        `, channelName, channelId),
	)
	notifyRootUser(subject, content)
}
