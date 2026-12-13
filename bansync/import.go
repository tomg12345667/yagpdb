package bansync

// Importing a server's existing bans onto its lists. The ban events only
// catch bans made after a server joins, so this brings the old ones along.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/botlabs-gg/yagpdb/v2/common"
	"github.com/botlabs-gg/yagpdb/v2/lib/discordgo"
)

const (
	maxImportedBans = 10000
	bansPageSize    = 1000
)

type ImportReport struct {
	Found     int
	Added     int // new list entries, counted once per list
	Skipped   int // made by ban sync or softbans
	Truncated bool
}

func (r *ImportReport) String() string {
	msg := fmt.Sprintf("Found %d bans here: added %d to your lists", r.Found, r.Added)
	if r.Skipped > 0 {
		msg += fmt.Sprintf(", skipped %d that came from ban sync or softbans", r.Skipped)
	}
	msg += "."
	if r.Truncated {
		msg += fmt.Sprintf(" Only the first %d bans were read.", maxImportedBans)
	}
	return msg
}

// fetchAllBans reads every ban in a server, a page at a time.
func fetchAllBans(guildID int64) (bans []*discordgo.GuildBan, truncated bool, err error) {
	var after int64
	for len(bans) < maxImportedBans {
		url := fmt.Sprintf("%s?limit=%d", discordgo.EndpointGuildBans(guildID), bansPageSize)
		if after != 0 {
			url += fmt.Sprintf("&after=%d", after)
		}

		body, err := common.BotSession.RequestWithBucketID("GET", url, nil, nil, discordgo.EndpointGuildBans(guildID))
		if err != nil {
			return bans, false, err
		}

		var page []*discordgo.GuildBan
		if err := json.Unmarshal(body, &page); err != nil {
			return bans, false, err
		}

		for _, b := range page {
			if b.User == nil {
				continue
			}
			bans = append(bans, b)
			if b.User.ID > after {
				after = b.User.ID
			}
		}

		if len(page) < bansPageSize {
			return bans, false, nil
		}
	}
	return bans[:maxImportedBans], true, nil
}

// ImportGuildBans adds a server's current bans to every list it's on, then
// hands the new entries to the other servers: auto-ban servers apply them
// straight away, approval servers get one summary instead of a message per ban.
func ImportGuildBans(ctx context.Context, guildID int64) (*ImportReport, error) {
	lists, err := GuildLists(ctx, guildID)
	if err != nil {
		return nil, err
	}

	bans, truncated, err := fetchAllBans(guildID)
	if err != nil {
		return nil, err
	}

	report := &ImportReport{Found: len(bans), Truncated: truncated}
	added := make(map[int64][]*Entry, len(lists))

	for _, b := range bans {
		if isSyncReason(b.Reason) || isSoftbanReason(b.Reason) {
			report.Skipped++
			continue
		}

		reason := strings.TrimSpace(b.Reason)
		if reason == "" {
			reason = "No reason given"
		}

		for _, list := range lists {
			e := &Entry{ListID: list.ID, UserID: b.User.ID, Reason: reason, SourceGuildID: guildID}
			inserted, err := AddEntry(ctx, e)
			if err != nil {
				return report, err
			}
			if inserted {
				added[list.ID] = append(added[list.ID], e)
				report.Added++
			}
		}
	}

	for _, list := range lists {
		if entries := added[list.ID]; len(entries) > 0 {
			shareImported(ctx, list, entries, guildID)
		}
	}

	return report, nil
}

func shareImported(ctx context.Context, list *List, entries []*Entry, sourceGuild int64) {
	guilds, err := ListGuilds(ctx, list.ID)
	if err != nil {
		logger.WithError(err).Error("ban sync: failed loading list servers for import")
		return
	}

	for _, g := range guilds {
		if g == sourceGuild {
			continue
		}

		cfg, err := GetGuildConfig(ctx, g)
		if err != nil {
			continue
		}

		if cfg.Mode == ModeAuto {
			for _, e := range entries {
				if _, err := ApplyBan(ctx, g, list, e, false); err != nil {
					logger.WithError(err).WithField("guild", g).Warn("ban sync: failed applying imported ban")
				}
			}
			continue
		}

		if cfg.ApprovalChannel == 0 {
			continue
		}

		msg := fmt.Sprintf("📥 **Ban Sync:** %s added %d bans to **%s**. Run `/syncbans` to review them (%d at a time).",
			guildName(sourceGuild), len(entries), list.Name, maxApprovalsPerSync)
		_, _ = common.BotSession.ChannelMessageSendComplex(cfg.ApprovalChannel, &discordgo.MessageSend{
			Content:         msg,
			AllowedMentions: discordgo.AllowedMentions{},
		})
	}
}

// RunImportAndReport runs an import in the background and posts the result in
// reportChannel, if one is given.
func RunImportAndReport(guildID, reportChannel int64) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
		defer cancel()

		report, err := ImportGuildBans(ctx, guildID)
		if reportChannel == 0 {
			if err != nil {
				logger.WithError(err).WithField("guild", guildID).Error("ban sync: import failed")
			}
			return
		}

		msg := "📤 **Ban Sync import:** "
		if err != nil {
			logger.WithError(err).WithField("guild", guildID).Error("ban sync: import failed")
			msg += "the import failed. Check that Halo has the Ban Members permission, then try again."
			if report != nil && report.Added > 0 {
				msg += fmt.Sprintf(" (%d bans were added before it stopped.)", report.Added)
			}
		} else {
			msg += report.String()
		}
		_, _ = common.BotSession.ChannelMessageSendComplex(reportChannel, &discordgo.MessageSend{
			Content:         msg,
			AllowedMentions: discordgo.AllowedMentions{},
		})
	}()
}
