package bansync

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/botlabs-gg/yagpdb/v2/bot"
	"github.com/botlabs-gg/yagpdb/v2/bot/eventsystem"
	"github.com/botlabs-gg/yagpdb/v2/commands"
	"github.com/botlabs-gg/yagpdb/v2/common"
	"github.com/botlabs-gg/yagpdb/v2/lib/dcmd"
	"github.com/botlabs-gg/yagpdb/v2/lib/discordgo"
	"github.com/botlabs-gg/yagpdb/v2/lib/dstate"
	"github.com/botlabs-gg/yagpdb/v2/web"
)

var _ bot.BotInitHandler = (*Plugin)(nil)
var _ commands.CommandProvider = (*Plugin)(nil)

func (p *Plugin) BotInit() {
	eventsystem.AddHandlerAsyncLast(p, handleBanAdd, eventsystem.EventGuildBanAdd)
	eventsystem.AddHandlerAsyncLast(p, handleBanRemove, eventsystem.EventGuildBanRemove)
	eventsystem.AddHandlerAsyncLast(p, handleMemberAdd, eventsystem.EventGuildMemberAdd)
	eventsystem.AddHandlerAsyncLast(p, handleApprovalInteraction, eventsystem.EventInteractionCreate)

	go runPeerListener()
}

func (p *Plugin) AddCommands() {
	commands.AddRootCommands(p, cmdSyncBans, cmdSyncCurrentBans, cmdSetupBan, cmdStaffAlerts)
}

// Each handler first checks the server is on a list, so servers that don't use
// ban sync only pay for one cheap query.
func onAList(ctx context.Context, guildID int64) bool {
	ok, err := GuildInAnyList(ctx, guildID)
	if err != nil {
		logger.WithError(err).Warn("ban sync: membership check failed")
	}
	return ok
}

func handleBanAdd(evt *eventsystem.EventData) (retry bool, err error) {
	data := evt.GuildBanAdd()
	if data.User == nil {
		return false, nil
	}
	// Give the ban a moment to show up in the API with its reason.
	time.Sleep(time.Second)
	if err := LogStaffBan(evt.Context(), data.GuildID, data.User); err != nil {
		logger.WithError(err).WithField("guild", data.GuildID).Warn("ban sync: failed logging ban to staff server")
	}
	if !onAList(evt.Context(), data.GuildID) {
		return false, nil
	}
	return false, HandleLocalBan(evt.Context(), data.GuildID, data.User)
}

func handleBanRemove(evt *eventsystem.EventData) (retry bool, err error) {
	data := evt.GuildBanRemove()
	if data.User == nil || !onAList(evt.Context(), data.GuildID) {
		return false, nil
	}
	return false, HandleLocalUnban(evt.Context(), data.GuildID, data.User)
}

func handleMemberAdd(evt *eventsystem.EventData) (retry bool, err error) {
	data := evt.GuildMemberAdd()
	if data.Member == nil || data.User == nil || !onAList(evt.Context(), data.GuildID) {
		return false, nil
	}
	return false, HandleMemberJoin(evt.Context(), data.GuildID, data.User)
}

// ---- commands ----

func dashboardLink(guildID int64) string {
	return web.ManageServerURL(guildID) + "/bansync"
}

var cmdSyncBans = &commands.YAGCommand{
	CmdCategory:         commands.CategoryModeration,
	Name:                "SyncBans",
	Description:         "Joins a ban list with its invite code and applies its bans, or re-applies the bans from this server's lists when run without a code.",
	Arguments:           []*dcmd.ArgDef{{Name: "Code", Help: "Invite code for a ban list", Type: dcmd.String}},
	SlashCommandEnabled: true,
	DefaultEnabled:      true,
	RunFunc: func(data *dcmd.Data) (any, error) {
		if denied := requireManager(data); denied != "" {
			return denied, nil
		}
		ctx := data.Context()
		guildID := data.GuildData.GS.ID
		code := ""
		if len(data.Args) > 0 && data.Args[0].Value != nil {
			code = strings.TrimSpace(data.Args[0].Str())
		}

		cfg, err := GetGuildConfig(ctx, guildID)
		if err != nil {
			return nil, err
		}

		var joinedMsg string
		if !cfg.HaloHandles() {
			cfg.Handler = HandlerHalo
			if err := SaveGuildConfig(ctx, cfg); err != nil {
				return nil, err
			}
			joinedMsg = "Halo now handles ban sync in this server, instead of the Ban Sync bot.\n"
		}

		if code != "" {
			list, err := ListByCode(ctx, code)
			if err != nil {
				return nil, err
			}
			if list == nil {
				return "That invite code doesn't match any ban list. Check it with whoever gave it to you.", nil
			}

			joined, err := JoinList(ctx, list.ID, guildID)
			if err != nil {
				return nil, err
			}
			if joined {
				joinedMsg += fmt.Sprintf("✅ Joined the ban list **%s** (%d bans, %d other servers).\n", list.Name, list.Bans, list.Servers)
			} else {
				joinedMsg += fmt.Sprintf("This server is already on **%s**.\n", list.Name)
			}

			// First time here: ask for approvals in this channel until they pick another.
			if cfg.Mode != ModeAuto && cfg.ApprovalChannel == 0 {
				cfg.ApprovalChannel = data.ChannelID
				if err := SaveGuildConfig(ctx, cfg); err != nil {
					return nil, err
				}
				joinedMsg += fmt.Sprintf("Approval requests will be posted in <#%d>. Change that with `/setupban`.\n", data.ChannelID)
			}
		} else {
			lists, err := GuildLists(ctx, guildID)
			if err != nil {
				return nil, err
			}
			if len(lists) == 0 {
				return "This server isn't on any ban list yet. Run `/syncbans` with an invite code to join one.", nil
			}
		}

		if cfg.Mode == ModeSendOnly {
			return joinedMsg + "📤 This server is in send-only mode: its bans go to the list, and nothing from the list is " +
				"applied here. Upload the bans you already have with `/synccurrentbans`.", nil
		}

		RunFullSyncAndReport(guildID, data.ChannelID)

		return joinedMsg + fmt.Sprintf("🔄 Syncing bans now (%s, %s). I'll post the result here when it's done.\nSettings: `/setupban` or <%s>",
			modeLabel(cfg.Mode), scopeLabel(cfg.Scope), dashboardLink(guildID)), nil
	},
}

var cmdSyncCurrentBans = &commands.YAGCommand{
	CmdCategory:         commands.CategoryModeration,
	Name:                "SyncCurrentBans",
	Description:         "Uploads this server's existing bans to every ban list it's on. Running it again only adds new ones.",
	RequireBotPerms:     [][]int64{{discordgo.PermissionAdministrator}, {discordgo.PermissionBanMembers}},
	SlashCommandEnabled: true,
	DefaultEnabled:      true,
	RunFunc: func(data *dcmd.Data) (any, error) {
		if denied := requireManager(data); denied != "" {
			return denied, nil
		}
		ctx := data.Context()
		guildID := data.GuildData.GS.ID

		lists, err := GuildLists(ctx, guildID)
		if err != nil {
			return nil, err
		}
		if len(lists) == 0 {
			return "This server isn't on any ban list yet. Join one with `/syncbans <code>` first.", nil
		}

		cfg, err := GetGuildConfig(ctx, guildID)
		if err != nil {
			return nil, err
		}
		if cfg.Mode == ModeAlert {
			return "This server is in alert-only mode, where Halo has no permission to read your bans. " +
				"Switch modes with `/setupban mode:auto` or `mode:approval` first.", nil
		}
		if !cfg.ShareBans {
			return "Sharing this server's bans is turned off. Turn it on with `/setupban share:on` first.", nil
		}

		RunImportAndReport(guildID, data.ChannelID)

		names := make([]string, 0, len(lists))
		for _, l := range lists {
			names = append(names, "**"+l.Name+"**")
		}
		return fmt.Sprintf("📤 Uploading this server's bans to %s. I'll post the result here when it's done.\n"+
			"Servers on auto ban apply them right away; servers on approval get one summary and review them with `/syncbans`.",
			strings.Join(names, ", ")), nil
	},
}

var (
	modeChoices = []*discordgo.ApplicationCommandOptionChoice{
		{Name: "Auto ban", Value: ModeAuto},
		{Name: "Request approval", Value: ModeApproval},
		{Name: "Alert only (no ban permission needed)", Value: ModeAlert},
		{Name: "Send only (share our bans, never receive)", Value: ModeSendOnly},
	}
	scopeChoices = []*discordgo.ApplicationCommandOptionChoice{
		{Name: "Only current members", Value: ScopeMembers},
		{Name: "Everyone on the list", Value: ScopeAll},
	}
	unbanChoices = []*discordgo.ApplicationCommandOptionChoice{
		{Name: "Send to other servers", Value: "send"},
		{Name: "Keep local", Value: "keep"},
	}
	onOffChoices = []*discordgo.ApplicationCommandOptionChoice{
		{Name: "On", Value: "on"},
		{Name: "Off", Value: "off"},
	}
)

var cmdSetupBan = &commands.YAGCommand{
	CmdCategory: commands.CategoryModeration,
	Name:        "SetupBan",
	Aliases:     []string{"bansync"},
	Description: "Shows or changes how this server handles bans from its ban lists. Run with no options to see the current settings.",
	ArgSwitches: []*dcmd.ArgDef{
		{Name: "mode", Help: "Ban automatically, or ask for approval", Type: dcmd.String, Choices: modeChoices},
		{Name: "who", Help: "Only current members, or everyone on the list", Type: dcmd.String, Choices: scopeChoices},
		{Name: "channel", Help: "Where approval requests are posted", Type: dcmd.Channel},
		{Name: "unbans", Help: "Send this server's unbans to the other servers, or keep them local", Type: dcmd.String, Choices: unbanChoices},
		{Name: "share", Help: "Share this server's bans to its lists", Type: dcmd.String, Choices: onOffChoices},
	},
	SlashCommandEnabled: true,
	DefaultEnabled:      true,
	RunFunc: func(data *dcmd.Data) (any, error) {
		if denied := requireManager(data); denied != "" {
			return denied, nil
		}
		ctx := data.Context()
		guildID := data.GuildData.GS.ID

		cfg, err := GetGuildConfig(ctx, guildID)
		if err != nil {
			return nil, err
		}

		changed := false
		var problems []string

		if v := switchStr(data, "mode"); v != "" {
			switch v {
			case ModeAuto, "automatic":
				cfg.Mode = ModeAuto
			case ModeApproval, "approve", "request":
				cfg.Mode = ModeApproval
			case ModeAlert, "alerts", "warn", "notify":
				cfg.Mode = ModeAlert
			case ModeSendOnly, "send", "share", "off":
				cfg.Mode = ModeSendOnly
			default:
				problems = append(problems, "`mode` must be `auto`, `approval`, `alert` or `sendonly`")
			}
			changed = true
		}
		if v := switchStr(data, "who"); v != "" {
			switch v {
			case ScopeMembers, "member":
				cfg.Scope = ScopeMembers
			case ScopeAll, "everyone":
				cfg.Scope = ScopeAll
			default:
				problems = append(problems, "`who` must be `members` or `all`")
			}
			changed = true
		}
		if sw := data.Switch("channel"); sw != nil && sw.Value != nil {
			if cs, ok := sw.Value.(*dstate.ChannelState); ok && cs != nil {
				cfg.ApprovalChannel = cs.ID
				changed = true
			}
		}
		if v := switchStr(data, "unbans"); v != "" {
			switch v {
			case "send", "share", "on", "yes":
				cfg.ShareUnbans = true
			case "keep", "local", "off", "no":
				cfg.ShareUnbans = false
			default:
				problems = append(problems, "`unbans` must be `send` or `keep`")
			}
			changed = true
		}
		if v := switchStr(data, "share"); v != "" {
			switch v {
			case "on", "yes", "true":
				cfg.ShareBans = true
			case "off", "no", "false":
				cfg.ShareBans = false
			default:
				problems = append(problems, "`share` must be `on` or `off`")
			}
			changed = true
		}

		if len(problems) > 0 {
			return "Nothing was changed: " + strings.Join(problems, ", ") + ".", nil
		}

		if changed {
			if err := SaveGuildConfig(ctx, cfg); err != nil {
				return nil, err
			}
		}

		lists, err := GuildLists(ctx, guildID)
		if err != nil {
			return nil, err
		}

		var sb strings.Builder
		if changed {
			sb.WriteString("✅ Saved.\n\n")
		}
		sb.WriteString("**Ban Sync settings**\n")
		if cfg.HaloHandles() {
			sb.WriteString("• Handled by: Halo\n")
		} else {
			sb.WriteString("• Handled by: the Ban Sync bot (run `/syncbans` here to switch to Halo)\n")
		}
		sb.WriteString("• List bans: " + modeLabel(cfg.Mode) + "\n")
		sb.WriteString("• Applies to: " + scopeLabel(cfg.Scope) + "\n")
		if cfg.ApprovalChannel != 0 {
			sb.WriteString(fmt.Sprintf("• Approval channel: <#%d>\n", cfg.ApprovalChannel))
		} else {
			sb.WriteString("• Approval channel: not set\n")
		}
		if cfg.HasStaffLink() {
			sb.WriteString(fmt.Sprintf("• Staff server: **%s** <#%d>: cards and alerts go there instead%s. Change it with `/staffalerts` in that server.\n",
				guildName(cfg.StaffGuild), cfg.StaffChannel, onOff(cfg.StaffBanLog, ", and this server's bans are logged there", "")))
		}
		sb.WriteString("• This server's bans: " + onOff(cfg.ShareBans, "shared to its lists", "not shared") + "\n")
		sb.WriteString("• This server's unbans: " + onOff(cfg.ShareUnbans, "sent to the other servers", "kept local") + "\n")
		if len(cfg.ApproverRoles) > 0 {
			roles := make([]string, 0, len(cfg.ApproverRoles))
			for _, r := range cfg.ApproverRoles {
				roles = append(roles, fmt.Sprintf("<@&%d>", r))
			}
			sb.WriteString("• Approver roles: " + strings.Join(roles, ", ") + "\n")
		}

		if len(lists) == 0 {
			sb.WriteString("\nNot on any ban list yet. Join one with `/syncbans <code>`.")
		} else {
			names := make([]string, 0, len(lists))
			for _, l := range lists {
				names = append(names, fmt.Sprintf("**%s** (%d bans)", l.Name, l.Bans))
			}
			sb.WriteString("\nLists: " + strings.Join(names, ", "))
		}

		if cfg.Mode != ModeAuto && cfg.Mode != ModeSendOnly && cardChannel(cfg) == 0 {
			sb.WriteString("\n\n⚠️ This mode needs a channel. Set one with the `channel` option.")
		}
		if cfg.Mode == ModeSendOnly {
			sb.WriteString("\n\nℹ️ Send only: this server's bans go to its lists, but nothing from the lists is applied here.")
			if !cfg.ShareBans {
				sb.WriteString(" ⚠️ Sharing is off too, so ban sync does nothing here. Turn it on with `share:on`.")
			}
		}
		if cfg.Mode == ModeAlert {
			sb.WriteString("\n\nℹ️ Alert only: I never ban here. I warn your moderators when someone on a list is a member, " +
				"and this server's own bans aren't shared.")
		}

		sb.WriteString(fmt.Sprintf("\n\nOptions: `mode`, `who`, `channel`, `unbans`, `share`. Dashboard: <%s>", dashboardLink(guildID)))
		return sb.String(), nil
	},
}

var cmdStaffAlerts = &commands.YAGCommand{
	CmdCategory: commands.CategoryModeration,
	Name:        "StaffAlerts",
	Description: "Run in your staff server's channel: posts another server's ban sync requests and alerts here, and logs its bans here. Run with no options to see what's linked.",
	ArgSwitches: []*dcmd.ArgDef{
		{Name: "server", Help: "ID of the server whose alerts should come here", Type: dcmd.String},
		{Name: "role", Help: "Staff role here that may press Ban / Ignore", Type: &commands.RoleArg{}},
		{Name: "bans", Help: "Also log every ban made in that server here", Type: dcmd.String, Choices: onOffChoices},
		{Name: "stop", Help: "Stop sending that server's alerts here", Type: dcmd.String, Choices: []*discordgo.ApplicationCommandOptionChoice{{Name: "Yes, stop", Value: "yes"}}},
	},
	SlashCommandEnabled: true,
	DefaultEnabled:      true,
	RunFunc: func(data *dcmd.Data) (any, error) {
		if denied := requireManager(data); denied != "" {
			return denied, nil
		}
		ctx := data.Context()
		staffGuild := data.GuildData.GS.ID

		serverArg := switchStr(data, "server")
		if serverArg == "" {
			links, err := StaffLinks(ctx, staffGuild)
			if err != nil {
				return nil, err
			}
			if len(links) == 0 {
				return "No server sends its ban sync alerts here yet. In the channel you want them in, run " +
					"`/staffalerts server:<main server ID> role:@Staff`.", nil
			}
			var sb strings.Builder
			sb.WriteString("**Servers sending their ban sync alerts here**\n")
			for _, c := range links {
				sb.WriteString(fmt.Sprintf("• **%s** (`%d`) → <#%d>, bans %s, buttons: %s\n", guildName(c.GuildID), c.GuildID,
					c.StaffChannel, onOff(c.StaffBanLog, "logged", "not logged"), staffRolesLabel(c.StaffRoles)))
			}
			return sb.String(), nil
		}

		mainID, err := strconv.ParseInt(strings.Trim(serverArg, "<>#` "), 10, 64)
		if err != nil || mainID <= 0 {
			return "`server` must be the main server's ID (right-click its icon → Copy Server ID, with Developer Mode on).", nil
		}
		if mainID == staffGuild {
			return "That's this server. Run this in your **staff** server, and give it the **main** server's ID.", nil
		}
		if bot.State.GetGuild(mainID) == nil {
			return "Halo isn't in that server, so it can't send its alerts here. Add Halo there first.", nil
		}
		if !common.IsOwner(data.Author.ID) {
			ms, err := bot.GetMember(mainID, data.Author.ID)
			ok := false
			if err == nil && ms != nil {
				ok, _ = bot.AdminOrPermMS(mainID, 0, ms, discordgo.PermissionManageGuild)
			}
			if !ok {
				return fmt.Sprintf("You need **Manage Server** in **%s** too, to send its alerts here.", guildName(mainID)), nil
			}
		}

		cfg, err := GetGuildConfig(ctx, mainID)
		if err != nil {
			return nil, err
		}

		if switchStr(data, "stop") != "" {
			if !cfg.HasStaffLink() || cfg.StaffGuild != staffGuild {
				return fmt.Sprintf("**%s** doesn't send its alerts here.", guildName(mainID)), nil
			}
			cfg.ClearStaffLink()
			if err := SaveGuildConfig(ctx, cfg); err != nil {
				return nil, err
			}
			return fmt.Sprintf("✅ Stopped. **%s**'s cards and alerts go back to its own channel.", guildName(mainID)), nil
		}

		newLink := cfg.StaffGuild != staffGuild
		cfg.StaffGuild = staffGuild
		cfg.StaffChannel = data.ChannelID
		if newLink {
			cfg.StaffRoles = []int64{}
			cfg.StaffBanLog = true
		}
		if sw := data.Switch("role"); sw != nil && sw.Value != nil {
			if r, ok := sw.Value.(*discordgo.Role); ok && r != nil {
				cfg.StaffRoles = []int64{r.ID}
			}
		}
		switch switchStr(data, "bans") {
		case "on":
			cfg.StaffBanLog = true
		case "off":
			cfg.StaffBanLog = false
		}
		if err := SaveGuildConfig(ctx, cfg); err != nil {
			return nil, err
		}

		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("✅ **%s**'s ban sync requests and alerts will be posted in <#%d> instead of its own channel.\n",
			guildName(mainID), data.ChannelID))
		sb.WriteString("• Its bans: " + onOff(cfg.StaffBanLog, "logged here", "not logged here") + "\n")
		sb.WriteString("• Who can press the buttons: " + staffRolesLabel(cfg.StaffRoles) + "\n")
		if !cfg.HaloHandles() {
			sb.WriteString("\nℹ️ The Ban Sync bot handles ban sync in that server, so it posts here instead of Halo. It must be in this server.")
		} else if cfg.Mode != ModeAlert && cfg.Mode != ModeSendOnly {
			sb.WriteString(fmt.Sprintf("\nHalo still needs **Ban Members** in **%s** for the Ban button to work.", guildName(mainID)))
		}
		return sb.String(), nil
	},
}

func staffRolesLabel(roles []int64) string {
	if len(roles) == 0 {
		return "members with Ban Members here"
	}
	out := make([]string, 0, len(roles))
	for _, r := range roles {
		out = append(out, fmt.Sprintf("<@&%d>", r))
	}
	return strings.Join(out, ", ")
}

func switchStr(data *dcmd.Data, name string) string {
	sw := data.Switch(name)
	if sw == nil || sw.Value == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(sw.Str()))
}

func modeLabel(mode string) string {
	switch mode {
	case ModeAuto:
		return "auto ban"
	case ModeAlert:
		return "alert only"
	case ModeSendOnly:
		return "send only"
	}
	return "request approval"
}

func scopeLabel(scope string) string {
	if scope == ScopeAll {
		return "everyone on the list"
	}
	return "only current members"
}

func onOff(v bool, yes, no string) string {
	if v {
		return yes
	}
	return no
}

// ---- approval requests ----

const approvalCustomIDPrefix = "bansync:"

const (
	actionBan    = "ban"
	actionIgnore = "ignore"
	actionUnban  = "unban"
	actionKeep   = "keep"
	actionDone   = "handled"
)

// The server the card is for is in the ID, because a staff server's cards
// are pressed in a different server from the one they act on.
func approvalCustomID(action string, listID, userID, guildID int64) string {
	return fmt.Sprintf("%s%s:%d:%d:%d", approvalCustomIDPrefix, action, listID, userID, guildID)
}

// parseApprovalCustomID also reads cards posted before the server was in the
// ID; guildID is 0 for those, meaning the server they were pressed in.
func parseApprovalCustomID(id string) (action string, listID, userID, guildID int64, ok bool) {
	if !strings.HasPrefix(id, approvalCustomIDPrefix) {
		return "", 0, 0, 0, false
	}
	parts := strings.Split(strings.TrimPrefix(id, approvalCustomIDPrefix), ":")
	if len(parts) != 3 && len(parts) != 4 {
		return "", 0, 0, 0, false
	}
	listID, err1 := strconv.ParseInt(parts[1], 10, 64)
	userID, err2 := strconv.ParseInt(parts[2], 10, 64)
	if err1 != nil || err2 != nil {
		return "", 0, 0, 0, false
	}
	if len(parts) == 4 {
		var err error
		if guildID, err = strconv.ParseInt(parts[3], 10, 64); err != nil || guildID == 0 {
			return "", 0, 0, 0, false
		}
	}
	return parts[0], listID, userID, guildID, true
}

func postApproval(ctx context.Context, cfg *GuildConfig, channelID int64, kind string, list *List, userID int64, reason, source string) error {
	guildID := cfg.GuildID
	// In a staff server, say which server the card is about.
	toStaff := cfg.HasStaffLink() && channelID == cfg.StaffChannel
	where := "here"
	if toStaff {
		where = "in **" + guildName(guildID) + "**"
	}
	user, _ := common.BotSession.User(userID)
	userStr := fmt.Sprintf("<@%d> (`%d`)", userID, userID)
	if user != nil {
		userStr = fmt.Sprintf("%s <@%d> (`%d`)", user.String(), userID, userID)
	}

	embed := &discordgo.MessageEmbed{
		Fields: []*discordgo.MessageEmbedField{
			{Name: "User", Value: userStr},
			{Name: "Ban list", Value: list.Name, Inline: true},
		},
		Timestamp: time.Now().Format(time.RFC3339),
	}
	if user != nil {
		embed.Thumbnail = &discordgo.MessageEmbedThumbnail{URL: user.AvatarURL("128")}
	}
	if toStaff {
		embed.Fields = append([]*discordgo.MessageEmbedField{{Name: "Server", Value: guildName(guildID)}}, embed.Fields...)
	}

	var buttons []discordgo.InteractiveComponent
	if kind == pendingAlert {
		embed.Title = "⚠️ A member is on a ban list"
		embed.Color = 0xf1c40f
		embed.Description = "Ban sync is in alert-only mode " + where + ", so nothing was done. Your moderators decide."
		embed.Fields = append(embed.Fields,
			&discordgo.MessageEmbedField{Name: "Banned in", Value: source, Inline: true},
			&discordgo.MessageEmbedField{Name: "Reason", Value: truncate(reason, 1000)})
		buttons = []discordgo.InteractiveComponent{
			discordgo.Button{Label: "Mark handled", Style: discordgo.SecondaryButton, CustomID: approvalCustomID(actionDone, list.ID, userID, guildID)},
		}
	} else if kind == pendingBan {
		embed.Title = "🔨 Ban requested by a ban list"
		embed.Color = 0xd64848
		embed.Fields = append(embed.Fields,
			&discordgo.MessageEmbedField{Name: "Banned in", Value: source, Inline: true},
			&discordgo.MessageEmbedField{Name: "Reason", Value: truncate(reason, 1000)})
		buttons = []discordgo.InteractiveComponent{
			discordgo.Button{Label: "Ban", Style: discordgo.DangerButton, CustomID: approvalCustomID(actionBan, list.ID, userID, guildID)},
			discordgo.Button{Label: "Ignore", Style: discordgo.SecondaryButton, CustomID: approvalCustomID(actionIgnore, list.ID, userID, guildID)},
		}
	} else {
		embed.Title = "🔓 Unban requested by a ban list"
		embed.Color = 0x62c65f
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Why", Value: truncate(reason, 1000)})
		embed.Description = "This user was banned " + where + " by ban sync and has been unbanned on the list."
		buttons = []discordgo.InteractiveComponent{
			discordgo.Button{Label: "Unban", Style: discordgo.SuccessButton, CustomID: approvalCustomID(actionUnban, list.ID, userID, guildID)},
			discordgo.Button{Label: "Keep banned", Style: discordgo.SecondaryButton, CustomID: approvalCustomID(actionKeep, list.ID, userID, guildID)},
		}
	}

	msg, err := common.BotSession.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
		Embeds:          []*discordgo.MessageEmbed{embed},
		Components:      []discordgo.TopLevelComponent{discordgo.ActionsRow{Components: buttons}},
		AllowedMentions: discordgo.AllowedMentions{},
	})
	if err != nil {
		return err
	}

	return setPendingMessage(ctx, guildID, userID, kind, channelID, msg.ID)
}

func truncate(s string, n int) string {
	if s == "" {
		return "No reason given"
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func handleApprovalInteraction(evt *eventsystem.EventData) (retry bool, err error) {
	ic := evt.InteractionCreate()
	if ic.GuildID == 0 || ic.Type != discordgo.InteractionMessageComponent || ic.Member == nil || ic.Message == nil {
		return false, nil
	}

	action, listID, userID, guildID, ok := parseApprovalCustomID(ic.MessageComponentData().CustomID)
	if !ok {
		return false, nil
	}
	if guildID == 0 {
		guildID = ic.GuildID
	}

	err = evt.Session.CreateInteractionResponse(ic.ID, ic.Token, &discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredMessageUpdate})
	if err != nil {
		return false, err
	}

	reply := func(content string) {
		_, err := evt.Session.CreateFollowupMessage(common.BotApplication.ID, ic.Token, &discordgo.WebhookParams{Content: content, Flags: discordgo.MessageFlagsEphemeral})
		if err != nil {
			logger.WithError(err).Error("ban sync: failed replying to approval")
		}
	}

	ctx := evt.Context()
	if !canDecide(ctx, ic, guildID) {
		if guildID != ic.GuildID {
			reply("You need this server's ban sync staff role (or Ban Members here) to decide these requests.")
		} else {
			reply("You need the **Ban Members** permission, or an approver role, to decide ban sync requests.")
		}
		return false, nil
	}

	kind := pendingBan
	switch action {
	case actionUnban, actionKeep:
		kind = pendingUnban
	case actionDone:
		kind = pendingAlert
	}

	claimed, err := takePending(ctx, guildID, userID, kind)
	if err != nil {
		reply("Something went wrong, please try again.")
		return false, err
	}
	if !claimed {
		closeApproval(ic, "Already handled", 0x808080)
		reply("This request was already handled.")
		return false, nil
	}

	list, _ := GetList(ctx, listID)
	listName := "a ban list"
	if list != nil {
		listName = list.Name
	} else {
		list = &List{ID: listID, Name: listName}
	}
	mod := ic.Member.User

	switch action {
	case actionBan:
		entry, err := GetEntry(ctx, listID, userID)
		if err != nil {
			reply("Something went wrong, please try again.")
			return false, err
		}
		if entry == nil {
			closeApproval(ic, "No longer on the list, nothing done", 0x808080)
			return false, nil
		}
		markOwnAction(pendingBan, guildID, userID)
		reason := syncReason(list, fmt.Sprintf("%s (from %s, approved by %s)", entry.Reason, entrySource(entry), mod.String()))
		if err := common.BotSession.GuildBanCreateWithReason(guildID, userID, reason, 0); err != nil {
			_, _ = addPending(ctx, guildID, userID, pendingBan, listID)
			reply("Discord refused the ban. Check that Halo's role in " + guildName(guildID) + " is above theirs and has Ban Members: " + err.Error())
			return false, nil
		}
		closeApproval(ic, fmt.Sprintf("Banned by %s", mod.Mention()), 0xd64848)

	case actionIgnore:
		if err := IgnoreUser(ctx, guildID, userID); err != nil {
			return false, err
		}
		closeApproval(ic, fmt.Sprintf("Ignored by %s. This list ban won't be applied here.", mod.Mention()), 0x808080)

	case actionUnban:
		markOwnAction(pendingUnban, guildID, userID)
		err := common.BotSession.GuildBanDeleteWithReason(guildID, userID, syncReason(list, "Unban approved by "+mod.String()))
		if err != nil && !isNotFound(err) {
			_, _ = addPending(ctx, guildID, userID, pendingUnban, listID)
			reply("Discord refused the unban: " + err.Error())
			return false, nil
		}
		closeApproval(ic, fmt.Sprintf("Unbanned by %s", mod.Mention()), 0x62c65f)

	case actionKeep:
		closeApproval(ic, fmt.Sprintf("Kept banned by %s", mod.Mention()), 0x808080)

	case actionDone:
		// Handled once means no repeat alerts for them here.
		if err := IgnoreUser(ctx, guildID, userID); err != nil {
			return false, err
		}
		closeApproval(ic, fmt.Sprintf("Handled by %s", mod.Mention()), 0x62c65f)
	}

	return false, nil
}

// closeApproval writes the outcome on the request and removes its buttons.
func closeApproval(ic *discordgo.InteractionCreate, status string, color int) {
	if len(ic.Message.Embeds) == 0 {
		return
	}
	embed := ic.Message.Embeds[0]
	embed.Color = color
	embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Status", Value: status})

	_, err := common.BotSession.ChannelMessageEditComplex(&discordgo.MessageEdit{
		ID:         ic.Message.ID,
		Channel:    ic.ChannelID,
		Embeds:     []*discordgo.MessageEmbed{embed},
		Components: []discordgo.TopLevelComponent{},
	})
	if err != nil {
		logger.WithError(err).Warn("ban sync: failed updating approval message")
	}
}

// canDecide: the bot owners, Ban Members (or admin), or one of the server's
// approver roles. On a card in a staff server: the staff roles, or Ban
// Members (or admin) in the staff server.
func canDecide(ctx context.Context, ic *discordgo.InteractionCreate, guildID int64) bool {
	if common.IsOwner(ic.Member.User.ID) {
		return true // the bot owners can act in any server
	}
	if guildID != ic.GuildID {
		cfg, err := GetGuildConfig(ctx, guildID)
		if err != nil || !cfg.HasStaffLink() || cfg.StaffGuild != ic.GuildID {
			return false // not (or no longer) this server's staff server
		}
		for _, role := range ic.Member.Roles {
			for _, allowed := range cfg.StaffRoles {
				if role == allowed {
					return true
				}
			}
		}
		ok, err := bot.AdminOrPermMS(ic.GuildID, ic.ChannelID, dstate.MemberStateFromMember(ic.Member), discordgo.PermissionBanMembers)
		return err == nil && ok
	}
	if cfg, err := GetGuildConfig(ctx, ic.GuildID); err == nil {
		for _, role := range ic.Member.Roles {
			for _, allowed := range cfg.ApproverRoles {
				if role == allowed {
					return true
				}
			}
		}
	}

	ok, err := bot.AdminOrPermMS(ic.GuildID, ic.ChannelID, dstate.MemberStateFromMember(ic.Member), discordgo.PermissionBanMembers)
	return err == nil && ok
}

// closeMessage marks an earlier card as finished, for when there's no button
// press to edit it from.
func closeMessage(channelID, messageID int64, status string, color int) {
	msg, err := common.BotSession.ChannelMessage(channelID, messageID)
	if err != nil || len(msg.Embeds) == 0 {
		return
	}
	embed := msg.Embeds[0]
	embed.Color = color
	embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Status", Value: status})
	_, err = common.BotSession.ChannelMessageEditComplex(&discordgo.MessageEdit{
		ID:         messageID,
		Channel:    channelID,
		Embeds:     []*discordgo.MessageEmbed{embed},
		Components: []discordgo.TopLevelComponent{},
	})
	if err != nil {
		logger.WithError(err).Warn("ban sync: failed closing card")
	}
}

// requireManager allows members with Manage Server (or admins) and the bot
// owners, who can set up ban sync in any server. It returns a message for
// everyone else.
func requireManager(data *dcmd.Data) string {
	if common.IsOwner(data.Author.ID) {
		return ""
	}
	ok, err := bot.AdminOrPermMS(data.GuildData.GS.ID, data.ChannelID, data.GuildData.MS, discordgo.PermissionManageGuild)
	if err == nil && ok {
		return ""
	}
	return "You need the **Manage Server** permission to set up ban sync here."
}
