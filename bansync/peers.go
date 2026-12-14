package bansync

// Halo and the standalone Ban Sync bot share the same ban lists. Each acts
// only for the servers it handles, so when one of them changes a list it
// tells the other through Postgres NOTIFY on this channel, and the other
// applies the change to its own servers.

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/botlabs-gg/yagpdb/v2/common"
	"github.com/botlabs-gg/yagpdb/v2/lib/discordgo"
	"github.com/lib/pq"
)

const peerChannel = "bansync"

const (
	peerOpBan    = "ban"
	peerOpUnban  = "unban"
	peerOpImport = "import"
)

// PeerEvent is the JSON both bots send. Keep in step with the Ban Sync bot.
type PeerEvent struct {
	Op          string `json:"op"`
	Origin      string `json:"origin"`
	ListID      int64  `json:"list_id"`
	UserID      int64  `json:"user_id,omitempty"`
	SourceGuild int64  `json:"source_guild,omitempty"`
	Why         string `json:"why,omitempty"`
	Count       int    `json:"count,omitempty"`
}

func notifyPeers(ctx context.Context, ev PeerEvent) {
	ev.Origin = HandlerHalo
	payload, err := json.Marshal(ev)
	if err != nil {
		return
	}
	if _, err := common.PQ.ExecContext(ctx, `SELECT pg_notify($1, $2)`, peerChannel, string(payload)); err != nil {
		logger.WithError(err).Warn("ban sync: failed notifying the Ban Sync bot")
	}
}

func peerDSN() string {
	dbName := common.ConfPQDB.GetString()
	if dbName == "" {
		dbName = "yagpdb"
	}
	host := common.ConfPQHost.GetString()
	if host == "" {
		host = "localhost"
	}
	dsn := fmt.Sprintf("host=%s user=%s dbname=%s sslmode=disable", host, common.ConfPQUsername.GetString(), dbName)
	if pass := common.ConfPQPassword.GetString(); pass != "" {
		dsn += " password='" + pass + "'"
	}
	return dsn
}

// runPeerListener receives the Ban Sync bot's list changes for as long as
// the bot runs, reconnecting on its own when the database connection drops.
func runPeerListener() {
	listener := pq.NewListener(peerDSN(), 2*time.Second, time.Minute, func(ev pq.ListenerEventType, err error) {
		if err != nil {
			logger.WithError(err).Warn("ban sync: peer listener connection problem")
		}
	})
	if err := listener.Listen(peerChannel); err != nil {
		logger.WithError(err).Error("ban sync: could not listen for the Ban Sync bot")
		return
	}

	for {
		select {
		case n := <-listener.Notify:
			if n == nil {
				continue // reconnected; nothing was lost that a /syncbans can't recover
			}
			go handlePeerPayload(n.Extra)
		case <-time.After(90 * time.Second):
			go listener.Ping()
		}
	}
}

func handlePeerPayload(payload string) {
	var ev PeerEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil || ev.Origin == HandlerHalo {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	if err := handlePeerEvent(ctx, ev); err != nil {
		logger.WithError(err).Warn("ban sync: failed handling a Ban Sync bot event")
	}
}

func handlePeerEvent(ctx context.Context, ev PeerEvent) error {
	list, err := GetList(ctx, ev.ListID)
	if err != nil || list == nil {
		return err
	}

	switch ev.Op {
	case peerOpBan:
		entry, err := GetEntry(ctx, ev.ListID, ev.UserID)
		if err != nil || entry == nil {
			return err
		}
		propagateBanLocal(ctx, list, entry, ev.SourceGuild)

	case peerOpUnban:
		propagateUnbanLocal(ctx, list, ev.UserID, ev.SourceGuild, ev.Why)

	case peerOpImport:
		guilds, err := ListGuilds(ctx, list.ID)
		if err != nil {
			return err
		}
		for _, g := range guilds {
			if g == ev.SourceGuild {
				continue
			}
			cfg, err := GetGuildConfig(ctx, g)
			if err != nil || !cfg.HaloHandles() || !cfg.Receives() {
				continue
			}
			if cfg.Mode == ModeAuto {
				if _, err := FullSync(ctx, g); err != nil {
					logger.WithError(err).WithField("guild", g).Warn("ban sync: sync after import failed")
				}
				continue
			}
			postImportSummary(cfg, ev.SourceGuild, ev.Count, list)
		}
	}
	return nil
}

func postImportSummary(cfg *GuildConfig, sourceGuild int64, count int, list *List) {
	if cfg.ApprovalChannel == 0 {
		return
	}
	msg := fmt.Sprintf("📥 **Ban Sync:** %s added %d bans to **%s**. Run `/syncbans` to review them (%d at a time).",
		guildName(sourceGuild), count, list.Name, maxApprovalsPerSync)
	_, _ = common.BotSession.ChannelMessageSendComplex(cfg.ApprovalChannel, &discordgo.MessageSend{
		Content:         msg,
		AllowedMentions: discordgo.AllowedMentions{},
	})
}
