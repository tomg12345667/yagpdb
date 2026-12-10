package moderation

// Softban: ban a member to delete their recent messages, then unban them
// straight away so they can rejoin. Settings live in their own table so the
// generated moderation_configs model doesn't need regenerating.

import (
	"context"
	"database/sql"
	"time"
	"unicode/utf8"

	"emperror.dev/errors"
	"github.com/botlabs-gg/yagpdb/v2/bot"
	"github.com/botlabs-gg/yagpdb/v2/commands"
	"github.com/botlabs-gg/yagpdb/v2/common"
	"github.com/botlabs-gg/yagpdb/v2/lib/dcmd"
	"github.com/botlabs-gg/yagpdb/v2/lib/discordgo"
	"github.com/botlabs-gg/yagpdb/v2/lib/dstate"
	"github.com/lib/pq"
	"github.com/volatiletech/sqlboiler/v4/types"
)

const (
	DefaultSoftbanDeleteDays = 1
	DefaultSoftbanDMMessage  = "You have been {{.ModAction}}\n**Reason:** {{.Reason}}\n\nYour recent messages were removed. You can rejoin the server."
)

var MASoftbanned = ModlogAction{Prefix: "Softbanned", Emoji: "🧹", Color: 0xe67e22}

const softbanSchema = `
CREATE TABLE IF NOT EXISTS moderation_softban_configs (
	guild_id BIGINT PRIMARY KEY,
	enabled BOOLEAN NOT NULL DEFAULT false,
	cmd_roles BIGINT[] NOT NULL DEFAULT '{}',
	reason_optional BOOLEAN NOT NULL DEFAULT false,
	message TEXT NOT NULL DEFAULT '',
	delete_days INT NOT NULL DEFAULT 1,
	updated_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now()
);
`

func init() {
	DBSchemas = append(DBSchemas, softbanSchema)
	ModerationCommands = append(ModerationCommands, cmdSoftban)
}

// loadSoftbanConfig fills the softban fields of config from the database,
// falling back to defaults when the server has never saved them.
func loadSoftbanConfig(ctx context.Context, config *Config) error {
	config.SoftbanDeleteDays = DefaultSoftbanDeleteDays

	var roles pq.Int64Array
	var deleteDays int64
	err := common.PQ.QueryRowContext(ctx, `SELECT enabled, cmd_roles, reason_optional, message, delete_days
FROM moderation_softban_configs WHERE guild_id = $1`, config.GuildID).
		Scan(&config.SoftbanEnabled, &roles, &config.SoftbanReasonOptional, &config.SoftbanMessage, &deleteDays)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return errors.WithMessage(err, "load softban config")
	}

	config.SoftbanCmdRoles = types.Int64Array(roles)
	config.SoftbanDeleteDays = deleteDays
	return nil
}

func saveSoftbanConfig(ctx context.Context, config *Config) error {
	deleteDays := clampSoftbanDeleteDays(int(config.SoftbanDeleteDays))
	roles := []int64(config.SoftbanCmdRoles)
	if roles == nil {
		roles = []int64{}
	}

	_, err := common.PQ.ExecContext(ctx, `INSERT INTO moderation_softban_configs
	(guild_id, enabled, cmd_roles, reason_optional, message, delete_days, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, now())
ON CONFLICT (guild_id) DO UPDATE SET
	enabled = EXCLUDED.enabled,
	cmd_roles = EXCLUDED.cmd_roles,
	reason_optional = EXCLUDED.reason_optional,
	message = EXCLUDED.message,
	delete_days = EXCLUDED.delete_days,
	updated_at = now()`,
		config.GuildID, config.SoftbanEnabled, pq.Int64Array(roles), config.SoftbanReasonOptional, config.SoftbanMessage, deleteDays)
	return errors.WithMessage(err, "save softban config")
}

func clampSoftbanDeleteDays(days int) int {
	if days < 1 {
		return 1
	}
	if days > 7 {
		return 7
	}
	return days
}

// SoftbanUser bans the user to delete the last deleteDays days of their
// messages, then unbans them. If the unban keeps failing, the user is left
// banned and the error says so, so a moderator can unban them by hand.
func SoftbanUser(config *Config, guildID int64, channel *dstate.ChannelState, message *discordgo.Message, author *discordgo.User, reason string, user *discordgo.User, deleteDays int, executedFromCommandTemplate bool) error {
	config, err := BotCachedGetConfigIfNotSet(guildID, config)
	if err != nil {
		return common.ErrWithCaller(err)
	}

	var channelID int64
	if channel != nil {
		channelID = channel.ID
	}

	gs := bot.State.GetGuild(guildID)
	if gs == nil {
		return errors.New("failed finding the server")
	}

	hasPerms, err := bot.BotHasPermissionGS(gs, channelID, discordgo.PermissionBanMembers)
	if err != nil {
		return errors.New("error checking if bot has required perms to moderate a member")
	}
	if !hasPerms {
		return errors.New("The bot is missing permission to ban members")
	}

	member, memberNotFound := getMemberWithFallback(gs, user)
	if !memberNotFound {
		botMember, err := bot.GetMember(guildID, common.BotUser.ID)
		if err != nil {
			return errors.New("failed fetching bot member to check hierarchy")
		}
		if above := bot.IsMemberAbove(gs, botMember, member); !above {
			return errors.New("cannot softban a member who is ranked higher than the bot")
		}

		// DM before the ban, while we still share a server with them.
		sendPunishDM(config, softbanDMMessage(config), MASoftbanned, gs, channel, message, author, member, 0, reason, -1, executedFromCommandTemplate)
	}

	logLink := ""
	if channelID != 0 {
		logLink = CreateLogs(guildID, channelID, author)
	}

	fullReason := "Softban: " + reason
	if author.ID != common.BotUser.ID {
		fullReason = author.String() + ": " + fullReason
	}

	err = common.BotSession.GuildBanCreateWithReason(guildID, user.ID, fullReason, clampSoftbanDeleteDays(deleteDays))
	if err != nil {
		return err
	}

	// Unban right away; retry briefly in case Discord hiccups.
	unbanReason := author.String() + ": Softban (automatic unban)"
	for attempt := 0; attempt < 3; attempt++ {
		err = common.BotSession.GuildBanDeleteWithReason(guildID, user.ID, unbanReason)
		if err == nil {
			break
		}
		if notBanned, _ := isNotFound(err); notBanned {
			err = nil
			break
		}
		time.Sleep(time.Second * time.Duration(attempt+1))
	}
	if err != nil {
		logger.WithError(err).WithField("guild", guildID).Error("softban: failed unbanning user")
		return errors.New("The messages were removed, but unbanning failed, so the user is still banned. Unban them with the unban command.")
	}

	logger.WithField("guild_id", guildID).Infof("MODERATION: %s %s %s with reason %q", author.Username, MASoftbanned.Prefix, user.Username, reason)

	err = CreateModlogEmbed(config, author, MASoftbanned, user, reason, logLink)
	if err != nil {
		logger.WithError(err).WithField("guild", guildID).Error("Failed creating mod log embed")
	}

	return err
}

func softbanDMMessage(config *Config) string {
	if config.SoftbanMessage != "" {
		return config.SoftbanMessage
	}
	return DefaultSoftbanDMMessage
}

var cmdSoftban = &commands.YAGCommand{
	CustomEnabled: true,
	CmdCategory:   commands.CategoryModeration,
	Name:          "Softban",
	Description:   "Bans and immediately unbans a member to delete their recent messages. They can rejoin. Set days of messages to delete with -ddays (1 to 7)",
	RequiredArgs:  1,
	Arguments: []*dcmd.ArgDef{
		{Name: "User", Type: dcmd.UserID},
		{Name: "Reason", Type: dcmd.String},
	},
	ArgSwitches: []*dcmd.ArgDef{
		{Name: "ddays", Help: "Number of days of messages to delete (1 to 7)", Type: &dcmd.IntArg{Min: 1, Max: 7}},
	},
	RequiredDiscordPermsHelp: "BanMembers or ManageGuild",
	RequireBotPerms:          [][]int64{{discordgo.PermissionAdministrator}, {discordgo.PermissionBanMembers}},
	SlashCommandEnabled:      true,
	DefaultEnabled:           false,
	IsResponseEphemeral:      false,
	RunFunc: func(parsed *dcmd.Data) (any, error) {
		if parsed.Context().Value(commands.CtxKeyExecutedByNestedCommandTemplate) == true {
			return nil, errors.New("cannot nest exec/execAdmin calls")
		}

		config, target, err := MBaseCmd(parsed, parsed.Args[0].Int64())
		if err != nil {
			return nil, err
		}

		reason := SafeArgString(parsed, 1)
		reason, err = MBaseCmdSecond(parsed, reason, config.SoftbanReasonOptional, discordgo.PermissionBanMembers, config.SoftbanCmdRoles, config.SoftbanEnabled, true)
		if err != nil {
			return nil, err
		}

		if utf8.RuneCountInString(reason) > 450 {
			return "Error: Reason too long (can be max 450 characters).", nil
		}

		err = checkHierarchy(parsed, parsed.Args[0].Int64())
		if err != nil {
			return nil, err
		}

		ddays := int(config.SoftbanDeleteDays)
		if parsed.Switches["ddays"].Value != nil {
			ddays = parsed.Switches["ddays"].Int()
		}

		var msg *discordgo.Message
		if parsed.TraditionalTriggerData != nil {
			msg = parsed.TraditionalTriggerData.Message
		}

		err = SoftbanUser(config, parsed.GuildData.GS.ID, parsed.GuildData.CS, msg, parsed.Author, reason, target, ddays, parsed.Context().Value(commands.CtxKeyExecutedByCommandTemplate) == true)
		if err != nil {
			return nil, err
		}

		return GenericCmdResp(MASoftbanned, target, 0, true, true), nil
	},
}
