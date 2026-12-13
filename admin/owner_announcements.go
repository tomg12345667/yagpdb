package admin

// Owner-only announcements. The dashboard homepage already shows the messages
// in the channel set by YAGPDB_ANNOUNCEMENTS_CHANNEL; this page posts to and
// deletes from that channel as the bot, so no new storage is needed.

import (
	"net/http"
	"strings"

	"github.com/botlabs-gg/yagpdb/v2/common"
	"github.com/botlabs-gg/yagpdb/v2/lib/discordgo"
	"github.com/botlabs-gg/yagpdb/v2/web"
	"github.com/botlabs-gg/yagpdb/v2/web/discordblog"
)

const maxAnnouncementLength = 2000

func (p *Plugin) handleGetAnnouncements(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	_, tmpl := web.GetBaseCPContextData(r.Context())

	channelID := web.AnnouncementsChannelID()
	tmpl["AnnouncementsChannelID"] = channelID
	tmpl["MaxAnnouncementLength"] = maxAnnouncementLength
	if channelID != 0 {
		tmpl["Announcements"] = discordblog.GetNewestPosts(25)
	}

	return tmpl, nil
}

func refreshAnnouncements(channelID int64) {
	if err := discordblog.Refresh(common.BotSession, channelID); err != nil {
		logger.WithError(err).Warn("owner panel: failed refreshing announcements")
	}
}

func (p *Plugin) handlePostAnnouncement(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	_, tmpl := web.GetBaseCPContextData(r.Context())

	channelID := web.AnnouncementsChannelID()
	if channelID == 0 {
		return tmpl.AddAlerts(web.ErrorAlert("Set YAGPDB_ANNOUNCEMENTS_CHANNEL first")), nil
	}

	title := strings.TrimSpace(r.FormValue("title"))
	body := strings.TrimSpace(r.FormValue("body"))
	if body == "" {
		return tmpl.AddAlerts(web.ErrorAlert("The announcement is empty")), nil
	}

	content := body
	if title != "" {
		content = "## " + title + "\n" + body
	}

	if len([]rune(content)) > maxAnnouncementLength {
		return tmpl.AddAlerts(web.ErrorAlert("Too long: Discord allows 2000 characters, title included")), nil
	}

	_, err := common.BotSession.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
		Content: content,
		// Never ping from the panel; the post is for the dashboard.
		AllowedMentions: discordgo.AllowedMentions{},
	})
	if err != nil {
		return tmpl.AddAlerts(web.ErrorAlert("Discord refused the post. Check that the bot can see and send messages in that channel: ", err.Error())), nil
	}

	refreshAnnouncements(channelID)
	return tmpl, nil
}

func (p *Plugin) handleDeleteAnnouncement(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	_, tmpl := web.GetBaseCPContextData(r.Context())

	channelID := web.AnnouncementsChannelID()
	if channelID == 0 {
		return tmpl.AddAlerts(web.ErrorAlert("No announcements channel is set")), nil
	}

	messageID, ok := formInt64(r, "message_id")
	if !ok {
		return tmpl.AddAlerts(web.ErrorAlert("Invalid announcement")), nil
	}

	err := common.BotSession.ChannelMessageDelete(channelID, messageID)
	if err != nil {
		return tmpl.AddAlerts(web.ErrorAlert("Couldn't delete it. Messages posted by someone else need the bot to have Manage Messages there: ", err.Error())), nil
	}

	refreshAnnouncements(channelID)
	return tmpl, nil
}
