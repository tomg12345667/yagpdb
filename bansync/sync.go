package bansync

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"emperror.dev/errors"
	"github.com/botlabs-gg/yagpdb/v2/bot"
	"github.com/botlabs-gg/yagpdb/v2/common"
	"github.com/botlabs-gg/yagpdb/v2/lib/discordgo"
	"github.com/mediocregopher/radix/v3"
)

const (
	// Bans and unbans Halo makes because of a list start with this, so they're
	// never shared back onto lists and only these get undone by synced unbans.
	syncReasonPrefix = "[Ban Sync"

	maxFullSyncEntries   = 2000
	maxApprovalsPerSync  = 25
	maxAuditReasonLength = 500
)

func isSyncReason(reason string) bool {
	// "[BanSync]" is what the standalone Ban Sync bot tags its bans with.
	return strings.HasPrefix(reason, syncReasonPrefix) || strings.HasPrefix(reason, "[BanSync]")
}

// Softbans are a ban and an instant unban to clear messages; they aren't
// meant to follow the user to other servers.
func isSoftbanReason(reason string) bool {
	return strings.HasPrefix(reason, "Softban: ") || strings.Contains(reason, ": Softban: ")
}

func syncReason(list *List, detail string) string {
	reason := fmt.Sprintf("%s: %s] %s", syncReasonPrefix, list.Name, detail)
	if utf8.RuneCountInString(reason) > maxAuditReasonLength {
		reason = string([]rune(reason)[:maxAuditReasonLength-1]) + "…"
	}
	return reason
}

// The ban and unban events don't carry a reason, so before Halo bans or unbans
// for a list it marks the user for a minute. The event handlers skip marked
// users, which keeps synced actions from bouncing back onto lists.
func markOwnAction(kind string, guildID, userID int64) {
	common.RedisPool.Do(radix.FlatCmd(nil, "SETEX", ownActionKey(kind, guildID, userID), 60, "1"))
}

func isOwnAction(kind string, guildID, userID int64) bool {
	var exists int
	common.RedisPool.Do(radix.FlatCmd(&exists, "EXISTS", ownActionKey(kind, guildID, userID)))
	return exists > 0
}

func ownActionKey(kind string, guildID, userID int64) string {
	return fmt.Sprintf("bansync_own_%s:%d:%d", kind, guildID, userID)
}

func isNotFound(err error) bool {
	cast, ok := err.(*discordgo.RESTError)
	return ok && cast.Response != nil && cast.Response.StatusCode == 404
}

// currentBan returns the server's ban for this user, or nil when there is none.
func currentBan(guildID, userID int64) (*discordgo.GuildBan, error) {
	ban, err := common.BotSession.GuildBan(guildID, userID)
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return ban, nil
}

func isMember(guildID, userID int64) bool {
	ms, err := bot.GetMember(guildID, userID)
	return err == nil && ms != nil
}

func guildName(guildID int64) string {
	if gs := bot.State.GetGuild(guildID); gs != nil {
		return gs.Name
	}
	if name := GuildNames(context.Background(), []int64{guildID})[guildID]; name != "" {
		return name
	}
	return fmt.Sprintf("server %d", guildID)
}

func entrySource(e *Entry) string {
	if e.SourceGuildID == 0 {
		return "the list owner"
	}
	return guildName(e.SourceGuildID)
}

// cardChannel is where a server's cards and alerts go: its staff server's
// channel when it has one Halo can reach, otherwise its own approval channel.
func cardChannel(cfg *GuildConfig) int64 {
	if cfg.HasStaffLink() && bot.State.GetGuild(cfg.StaffGuild) != nil {
		return cfg.StaffChannel
	}
	return cfg.ApprovalChannel
}

// ---- incoming events ----

// LogStaffBan posts a ban made in a server to its staff server, when it has
// one with the ban log turned on.
func LogStaffBan(ctx context.Context, guildID int64, user *discordgo.User) error {
	cfg, err := GetGuildConfig(ctx, guildID)
	if err != nil || !cfg.HaloHandles() || !cfg.StaffBanLog || !cfg.HasStaffLink() {
		return err
	}
	if bot.State.GetGuild(cfg.StaffGuild) == nil {
		return nil
	}

	reason := "Unknown (Halo needs Ban Members to read it)"
	if ban, err := currentBan(guildID, user.ID); err == nil {
		if ban == nil {
			return nil // already unbanned again, e.g. a softban
		}
		reason = strings.TrimSpace(ban.Reason)
		if reason == "" {
			reason = "No reason given"
		}
	}

	by := "Unknown"
	if log, err := common.BotSession.GuildAuditLog(guildID, 0, 0, discordgo.AuditLogActionMemberBanAdd, 10); err == nil {
		for _, e := range log.AuditLogEntries {
			if e.TargetID == user.ID {
				by = fmt.Sprintf("<@%d>", e.UserID)
				for _, u := range log.Users {
					if u.ID == e.UserID {
						by = fmt.Sprintf("%s (<@%d>)", u.String(), u.ID)
					}
				}
				break
			}
		}
	}

	embed := &discordgo.MessageEmbed{
		Title: "🔨 Banned in " + guildName(guildID),
		Color: 0xd64848,
		Fields: []*discordgo.MessageEmbedField{
			{Name: "User", Value: fmt.Sprintf("%s <@%d> (`%d`)", user.String(), user.ID, user.ID)},
			{Name: "Banned by", Value: by, Inline: true},
			{Name: "Reason", Value: truncate(reason, 1000)},
		},
		Thumbnail: &discordgo.MessageEmbedThumbnail{URL: user.AvatarURL("128")},
		Timestamp: time.Now().Format(time.RFC3339),
	}
	_, err = common.BotSession.ChannelMessageSendComplex(cfg.StaffChannel, &discordgo.MessageSend{
		Embeds:          []*discordgo.MessageEmbed{embed},
		AllowedMentions: discordgo.AllowedMentions{},
	})
	return err
}

// HandleLocalBan shares a ban made in a server onto that server's lists.
func HandleLocalBan(ctx context.Context, guildID int64, user *discordgo.User) error {
	if isOwnAction(pendingBan, guildID, user.ID) {
		return nil
	}

	cfg, err := GetGuildConfig(ctx, guildID)
	if err != nil || !cfg.HaloHandles() {
		return err // the Ban Sync bot handles this server
	}

	lists, err := GuildLists(ctx, guildID)
	if err != nil || len(lists) == 0 {
		return err
	}

	// They chose to ban this person themselves, so an earlier "ignore" no longer applies.
	_ = UnignoreUser(ctx, guildID, user.ID)

	if !cfg.ShareBans || cfg.Mode == ModeAlert {
		return nil
	}

	ban, err := currentBan(guildID, user.ID)
	if err != nil || ban == nil {
		return err
	}
	if isSyncReason(ban.Reason) || isSoftbanReason(ban.Reason) {
		return nil
	}

	reason := strings.TrimSpace(ban.Reason)
	if reason == "" {
		reason = "No reason given"
	}

	for _, list := range lists {
		entry := &Entry{ListID: list.ID, UserID: user.ID, Reason: reason, SourceGuildID: guildID}
		inserted, err := AddEntry(ctx, entry)
		if err != nil {
			return err
		}
		if inserted {
			PropagateBan(ctx, list, entry, guildID)
		}
	}
	return nil
}

// HandleLocalUnban either shares an unban with the other servers on the
// lists, or, when the server keeps unbans to itself, remembers to stop
// applying this user's list bans there.
func HandleLocalUnban(ctx context.Context, guildID int64, user *discordgo.User) error {
	if isOwnAction(pendingUnban, guildID, user.ID) {
		return nil
	}

	cfg, err := GetGuildConfig(ctx, guildID)
	if err != nil || !cfg.HaloHandles() || cfg.Mode == ModeAlert {
		return err
	}

	_, _ = takePending(ctx, guildID, user.ID, pendingBan)

	entries, err := GuildEntriesForUser(ctx, guildID, user.ID)
	if err != nil || len(entries) == 0 {
		return err
	}

	if !cfg.ShareUnbans {
		return IgnoreUser(ctx, guildID, user.ID)
	}

	for _, e := range entries {
		removed, err := RemoveEntry(ctx, e.ListID, e.UserID)
		if err != nil {
			return err
		}
		if !removed {
			continue
		}
		list, err := GetList(ctx, e.ListID)
		if err != nil || list == nil {
			continue
		}
		PropagateUnban(ctx, list, user.ID, guildID, "Unbanned in "+guildName(guildID))
	}
	return nil
}

// HandleMemberJoin applies a list ban to someone joining a server that only
// covers current members.
func HandleMemberJoin(ctx context.Context, guildID int64, user *discordgo.User) error {
	if user.Bot {
		return nil
	}

	entry, err := EntryForGuildUser(ctx, guildID, user.ID)
	if err != nil || entry == nil {
		return err
	}

	list, err := GetList(ctx, entry.ListID)
	if err != nil || list == nil {
		return err
	}

	_, err = ApplyBan(ctx, guildID, list, entry, true)
	return err
}

// ---- outgoing ----

// PropagateBan applies a new list entry to every server on the list except
// the one it came from: Halo's servers directly, the Ban Sync bot's through
// a notification.
func PropagateBan(ctx context.Context, list *List, entry *Entry, exceptGuild int64) {
	propagateBanLocal(ctx, list, entry, exceptGuild)
	notifyPeers(ctx, PeerEvent{Op: peerOpBan, ListID: list.ID, UserID: entry.UserID, SourceGuild: exceptGuild})
}

func propagateBanLocal(ctx context.Context, list *List, entry *Entry, exceptGuild int64) {
	guilds, err := ListGuilds(ctx, list.ID)
	if err != nil {
		logger.WithError(err).Error("ban sync: failed loading list servers")
		return
	}

	for _, g := range guilds {
		if g == exceptGuild {
			continue
		}
		if _, err := ApplyBan(ctx, g, list, entry, false); err != nil {
			logger.WithError(err).WithField("guild", g).Warn("ban sync: failed applying list ban")
		}
	}
}

type applyResult int

const (
	applySkipped applyResult = iota
	applyBanned
	applyRequested
	applyAlerted
)

// applyAlert warns the moderators of an alert-only server that a member is on
// a list. It never touches bans, so it works without moderator permissions.
func applyAlert(ctx context.Context, cfg *GuildConfig, list *List, entry *Entry, knownMember bool) (applyResult, error) {
	if cardChannel(cfg) == 0 {
		return applySkipped, nil
	}
	if !knownMember && !isMember(cfg.GuildID, entry.UserID) {
		return applySkipped, nil // alerted if they join
	}

	inserted, err := addPending(ctx, cfg.GuildID, entry.UserID, pendingAlert, list.ID)
	if err != nil || !inserted {
		return applySkipped, err
	}

	source := entrySource(entry)
	if entry.Moderator != "" {
		source += " (by " + entry.Moderator + ")"
	}
	if err := postApproval(ctx, cfg, cardChannel(cfg), pendingAlert, list, entry.UserID, entry.Reason, source); err != nil {
		_, _ = takePending(ctx, cfg.GuildID, entry.UserID, pendingAlert)
		return applySkipped, err
	}
	return applyAlerted, nil
}

// ApplyBan acts on one list entry in one server according to that server's
// settings. knownMember skips the membership lookup for someone who just joined.
func ApplyBan(ctx context.Context, guildID int64, list *List, entry *Entry, knownMember bool) (applyResult, error) {
	if ignored, err := IsIgnored(ctx, guildID, entry.UserID); err != nil || ignored {
		return applySkipped, err
	}

	if bot.State.GetGuild(guildID) == nil {
		return applySkipped, nil // bot isn't in that server any more
	}

	cfg, err := GetGuildConfig(ctx, guildID)
	if err != nil || !cfg.HaloHandles() {
		return applySkipped, err
	}

	if cfg.Mode == ModeSendOnly {
		return applySkipped, nil // shares its bans, receives nothing
	}
	if cfg.Mode == ModeAlert {
		return applyAlert(ctx, cfg, list, entry, knownMember)
	}

	if cfg.Scope == ScopeMembers && !knownMember && !isMember(guildID, entry.UserID) {
		return applySkipped, nil // handled when they join
	}

	ban, err := currentBan(guildID, entry.UserID)
	if err != nil || ban != nil {
		return applySkipped, err
	}

	if cfg.Mode == ModeAuto {
		markOwnAction(pendingBan, guildID, entry.UserID)
		reason := syncReason(list, entry.Reason+" (from "+entrySource(entry)+")")
		if err := common.BotSession.GuildBanCreateWithReason(guildID, entry.UserID, reason, 0); err != nil {
			return applySkipped, errors.WithMessage(err, "ban")
		}
		return applyBanned, nil
	}

	if cardChannel(cfg) == 0 {
		return applySkipped, nil // nowhere to ask; picked up by the next sync once a channel is set
	}

	inserted, err := addPending(ctx, guildID, entry.UserID, pendingBan, list.ID)
	if err != nil || !inserted {
		return applySkipped, err
	}

	source := entrySource(entry)
	if entry.Moderator != "" {
		source += " (by " + entry.Moderator + ")"
	}
	if err := postApproval(ctx, cfg, cardChannel(cfg), pendingBan, list, entry.UserID, entry.Reason, source); err != nil {
		_, _ = takePending(ctx, guildID, entry.UserID, pendingBan)
		return applySkipped, err
	}
	return applyRequested, nil
}

// PropagateUnban undoes list bans for this user in every other server on the
// list. Bans a server made itself are left alone, as are servers where the
// user is still on another of their lists.
func PropagateUnban(ctx context.Context, list *List, userID, exceptGuild int64, why string) {
	propagateUnbanLocal(ctx, list, userID, exceptGuild, why)
	notifyPeers(ctx, PeerEvent{Op: peerOpUnban, ListID: list.ID, UserID: userID, SourceGuild: exceptGuild, Why: why})
}

func propagateUnbanLocal(ctx context.Context, list *List, userID, exceptGuild int64, why string) {
	guilds, err := ListGuilds(ctx, list.ID)
	if err != nil {
		logger.WithError(err).Error("ban sync: failed loading list servers")
		return
	}

	for _, g := range guilds {
		if g == exceptGuild {
			continue
		}
		if err := applyUnban(ctx, g, list, userID, why); err != nil {
			logger.WithError(err).WithField("guild", g).Warn("ban sync: failed applying list unban")
		}
	}
}

func applyUnban(ctx context.Context, guildID int64, list *List, userID int64, why string) error {
	if bot.State.GetGuild(guildID) == nil {
		return nil
	}

	cfg, err := GetGuildConfig(ctx, guildID)
	if err != nil || !cfg.HaloHandles() {
		return err
	}

	if cfg.Mode == ModeSendOnly {
		return nil
	}
	if cfg.Mode == ModeAlert {
		if ch, msg, ok := takePendingMessage(ctx, guildID, userID, pendingAlert); ok && msg != 0 {
			closeMessage(ch, msg, "Taken off the list: "+why, 0x808080)
		}
		return nil
	}

	_, _ = takePending(ctx, guildID, userID, pendingBan)

	if still, err := EntryForGuildUser(ctx, guildID, userID); err != nil || still != nil {
		return err
	}

	ban, err := currentBan(guildID, userID)
	if err != nil || ban == nil || !isSyncReason(ban.Reason) {
		return err
	}

	if cfg.Mode == ModeAuto {
		markOwnAction(pendingUnban, guildID, userID)
		return common.BotSession.GuildBanDeleteWithReason(guildID, userID, syncReason(list, why))
	}

	if cardChannel(cfg) == 0 {
		return nil
	}

	inserted, err := addPending(ctx, guildID, userID, pendingUnban, list.ID)
	if err != nil || !inserted {
		return err
	}

	if err := postApproval(ctx, cfg, cardChannel(cfg), pendingUnban, list, userID, why, ""); err != nil {
		_, _ = takePending(ctx, guildID, userID, pendingUnban)
		return err
	}
	return nil
}

// ---- full sync ----

type SyncReport struct {
	Checked   int
	Banned    int
	Requested int
	Alerted   int
	Truncated bool
	Approvals bool
}

func (r *SyncReport) String() string {
	msg := fmt.Sprintf("Checked %d list bans: %d banned", r.Checked, r.Banned)
	if r.Requested > 0 {
		msg += fmt.Sprintf(", %d sent for approval", r.Requested)
	}
	if r.Alerted > 0 {
		msg += fmt.Sprintf(", %d current members flagged", r.Alerted)
	}
	msg += "."
	if r.Approvals {
		msg += fmt.Sprintf(" Only %d approval requests or alerts are posted per sync; run it again after handling them.", maxApprovalsPerSync)
	}
	if r.Truncated {
		msg += fmt.Sprintf(" Only the first %d bans were checked.", maxFullSyncEntries)
	}
	return msg
}

// FullSync applies every ban on a server's lists, using its settings.
func FullSync(ctx context.Context, guildID int64) (*SyncReport, error) {
	entries, err := EntriesForGuild(ctx, guildID, maxFullSyncEntries+1)
	if err != nil {
		return nil, err
	}

	report := &SyncReport{}
	if len(entries) > maxFullSyncEntries {
		entries = entries[:maxFullSyncEntries]
		report.Truncated = true
	}

	lists := make(map[int64]*List)
	for _, e := range entries {
		list, ok := lists[e.ListID]
		if !ok {
			list, err = GetList(ctx, e.ListID)
			if err != nil || list == nil {
				continue
			}
			lists[e.ListID] = list
		}

		report.Checked++
		res, err := ApplyBan(ctx, guildID, list, e, false)
		if err != nil {
			logger.WithError(err).WithField("guild", guildID).Warn("ban sync: full sync entry failed")
			continue
		}

		switch res {
		case applyBanned:
			report.Banned++
		case applyRequested, applyAlerted:
			if res == applyAlerted {
				report.Alerted++
			} else {
				report.Requested++
			}
			if report.Requested+report.Alerted >= maxApprovalsPerSync {
				report.Approvals = true
				return report, nil
			}
		}
	}

	return report, nil
}

// RunFullSyncAndReport runs a full sync in the background and posts the
// result in reportChannel, if one is given.
func RunFullSyncAndReport(guildID, reportChannel int64) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()

		report, err := FullSync(ctx, guildID)
		if reportChannel == 0 {
			return
		}

		msg := "🔄 **Ban Sync:** "
		if err != nil {
			logger.WithError(err).WithField("guild", guildID).Error("ban sync: full sync failed")
			msg += "the sync failed, please try again later."
		} else {
			msg += report.String()
		}
		_, _ = common.BotSession.ChannelMessageSendComplex(reportChannel, &discordgo.MessageSend{
			Content:         msg,
			AllowedMentions: discordgo.AllowedMentions{},
		})
	}()
}
