package rolebuttons

import (
	"context"
	"time"

	"emperror.dev/errors"
	"github.com/botlabs-gg/yagpdb/v2/bot/eventsystem"
	"github.com/botlabs-gg/yagpdb/v2/common"
	"github.com/botlabs-gg/yagpdb/v2/common/scheduledevents2"
	"github.com/botlabs-gg/yagpdb/v2/common/scheduledevents2/models"
	"github.com/botlabs-gg/yagpdb/v2/lib/discordgo"
)

func (p *Plugin) BotInit() {
	eventsystem.AddHandlerAsyncLast(p, handleClick, eventsystem.EventInteractionCreate)
	eventsystem.AddHandlerAsyncLast(p, handleMessageDelete, eventsystem.EventMessageDelete)

	// Temporary roles given by the old role commands still get removed on time.
	scheduledevents2.RegisterHandler("remove_member_role", legacyRemoveRoleData{}, handleLegacyRemoveRole)
}

type legacyRemoveRoleData struct {
	GuildID int64 `json:"guild_id"`
	GroupID int64 `json:"group_id"`
	UserID  int64 `json:"user_id"`
	RoleID  int64 `json:"role_id"`
}

func handleLegacyRemoveRole(evt *models.ScheduledEvent, data any) (bool, error) {
	d := data.(*legacyRemoveRoleData)
	err := common.BotSession.GuildMemberRoleRemove(d.GuildID, d.UserID, d.RoleID)
	if err != nil && common.IsDiscordErr(err, discordgo.ErrCodeUnknownMember, discordgo.ErrCodeUnknownRole, discordgo.ErrCodeMissingPermissions) {
		return false, nil
	}
	return scheduledevents2.CheckDiscordErrRetry(err), err
}

// ---- posting ----

// PostMenu posts the menu, or edits the message it's already on. oldChannel
// is where it was posted before (0 if never); moving it to another channel
// deletes the old message. The menu is saved, with its message ID.
func PostMenu(ctx context.Context, m *Menu, oldChannel int64) error {
	if m.ID == 0 {
		if err := SaveMenu(ctx, m); err != nil { // buttons need the menu's ID
			return err
		}
	}
	embed, rows := m.BuildMessage()

	if m.MessageID != 0 && oldChannel == m.ChannelID {
		edit := discordgo.NewMessageEdit(m.ChannelID, m.MessageID)
		edit.Embeds = []*discordgo.MessageEmbed{embed}
		edit.Components = rows
		empty := ""
		edit.Content = &empty
		_, err := common.BotSession.ChannelMessageEditComplex(edit)
		if err == nil {
			return SaveMenu(ctx, m)
		}
		if !common.IsDiscordErr(err, discordgo.ErrCodeUnknownMessage) {
			return explainDiscordErr(err)
		}
		// The message was deleted: post a new one.
	} else if m.MessageID != 0 && oldChannel != 0 {
		_ = common.BotSession.ChannelMessageDelete(oldChannel, m.MessageID)
	}

	msg, err := common.BotSession.ChannelMessageSendComplex(m.ChannelID, &discordgo.MessageSend{
		Embeds:          []*discordgo.MessageEmbed{embed},
		Components:      rows,
		AllowedMentions: discordgo.AllowedMentions{},
	})
	if err != nil {
		return explainDiscordErr(err)
	}
	m.MessageID = msg.ID
	return SaveMenu(ctx, m)
}

// DeleteMenu deletes a menu and its message.
func DeleteMenu(ctx context.Context, m *Menu) error {
	if m.MessageID != 0 {
		_ = common.BotSession.ChannelMessageDelete(m.ChannelID, m.MessageID)
	}
	return deleteMenu(ctx, m.GuildID, m.ID)
}

func explainDiscordErr(err error) error {
	switch {
	case common.IsDiscordErr(err, discordgo.ErrCodeMissingPermissions, discordgo.ErrCodeMissingAccess):
		return errors.New("Halo can't post in that channel. It needs View Channel, Send Messages and Embed Links there.")
	case common.IsDiscordErr(err, discordgo.ErrCodeUnknownChannel):
		return errors.New("That channel no longer exists. Pick another one.")
	}
	if code, msg := common.DiscordError(err); code != 0 {
		return errors.Errorf("Discord refused the menu: %s", msg)
	}
	return err
}

// A deleted menu message leaves the menu on the dashboard, ready to repost.
func handleMessageDelete(evt *eventsystem.EventData) (bool, error) {
	d := evt.MessageDelete()
	if d.GuildID == 0 {
		return false, nil
	}
	_, err := common.PQ.ExecContext(evt.Context(), `UPDATE rolebuttons_menus SET message_id = 0
WHERE guild_id = $1 AND channel_id = $2 AND message_id = $3`, d.GuildID, d.ChannelID, d.ID)
	return false, err
}

// ---- clicking ----

func handleClick(evt *eventsystem.EventData) (bool, error) {
	ic := evt.InteractionCreate()
	if ic.GuildID == 0 || ic.Type != discordgo.InteractionMessageComponent || ic.Member == nil || ic.Member.User == nil {
		return false, nil
	}
	menuID, optionID, ok := parseCustomID(ic.MessageComponentData().CustomID)
	if !ok {
		return false, nil
	}

	err := evt.Session.CreateInteractionResponse(ic.ID, ic.Token, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral},
	})
	if err != nil {
		return false, err
	}
	reply := func(text string) {
		_, err := evt.Session.EditOriginalInteractionResponse(common.BotApplication.ID, ic.Token, &discordgo.WebhookParams{
			Content: text, AllowedMentions: &discordgo.AllowedMentions{},
		})
		if err != nil {
			logger.WithError(err).Warn("role menus: failed replying to click")
		}
	}

	ctx := evt.Context()
	m, err := GetMenu(ctx, ic.GuildID, menuID)
	if err != nil {
		reply("Something went wrong. Try again in a moment.")
		return false, err
	}
	if m == nil {
		reply("This role menu was deleted.")
		return false, nil
	}
	section, opt := m.findOption(optionID)
	if opt == nil {
		reply("This button was removed from the menu. Ask staff to repost it from the dashboard.")
		return false, nil
	}

	out, refusal := Decide(ic.Member.Roles, section, opt)
	if refusal != "" {
		reply(refusal)
		return false, nil
	}

	text, err := apply(ctx, ic.GuildID, ic.Member.User.ID, out)
	reply(text)
	return false, err
}

// apply makes the role changes and returns what to tell the member.
func apply(ctx context.Context, guildID, userID int64, out Outcome) (string, error) {
	cantChange := func(roleID int64) string {
		return "Halo couldn't change your roles. Ask staff to check that Halo has **Manage Roles** and that its role is above <@&" +
			discordgo.StrID(roleID) + ">."
	}
	for _, r := range out.Remove {
		if err := common.BotSession.GuildMemberRoleRemove(guildID, userID, r); err != nil {
			if common.IsDiscordErr(err, discordgo.ErrCodeMissingPermissions) {
				return cantChange(r), nil
			}
			return "Something went wrong. Try again in a moment.", err
		}
		if err := scheduledevents2.CancelRemoveRole(ctx, guildID, userID, r); err != nil {
			logger.WithError(err).Warn("role menus: failed cancelling temporary role removal")
		}
	}
	if out.Add != 0 {
		if err := common.BotSession.GuildMemberRoleAdd(guildID, userID, out.Add); err != nil {
			if common.IsDiscordErr(err, discordgo.ErrCodeMissingPermissions) {
				return cantChange(out.Add), nil
			}
			return "Something went wrong. Try again in a moment.", err
		}
		if out.Temp > 0 {
			if err := scheduledevents2.ScheduleRemoveRole(ctx, guildID, userID, out.Add, time.Now().Add(out.Temp)); err != nil {
				return out.Message + "\n⚠️ Halo couldn't schedule its removal, so it will stay until you remove it.", err
			}
		} else if err := scheduledevents2.CancelRemoveRole(ctx, guildID, userID, out.Add); err != nil {
			logger.WithError(err).Warn("role menus: failed cancelling temporary role removal")
		}
	}
	return out.Message, nil
}
