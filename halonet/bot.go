package halonet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/botlabs-gg/yagpdb/v2/bot"
	"github.com/botlabs-gg/yagpdb/v2/bot/eventsystem"
	"github.com/botlabs-gg/yagpdb/v2/commands"
	"github.com/botlabs-gg/yagpdb/v2/common"
	"github.com/botlabs-gg/yagpdb/v2/lib/dcmd"
	"github.com/botlabs-gg/yagpdb/v2/lib/discordgo"
)

var (
	_ bot.BotInitHandler     = (*Plugin)(nil)
	_ bot.LateBotInitHandler = (*Plugin)(nil)
	_ bot.BotStopperHandler  = (*Plugin)(nil)

	stop = make(chan struct{})
)

func (p *Plugin) BotInit() {
	eventsystem.AddHandlerAsyncLast(p, handleAuditEntry, eventsystem.EventGuildAuditLogEntryCreate)
	commands.CommandStandbyHook = standbyHook
}

func (p *Plugin) LateBotInit() {
	if IsPeer() {
		logger.Infof("Halo Network: reporting to %s", confHubURL.GetString())
		go peerHeartbeatLoop()
		go peerForwardLoop()
	}
	go hubMonitorLoop()
}

func (p *Plugin) StopBot(wg *sync.WaitGroup) {
	close(stop)
	wg.Done()
}

// ---- moderation actions seen by this instance ----

func handleAuditEntry(evt *eventsystem.EventData) (bool, error) {
	a := evt.GuildAuditLogEntryCreate()
	if a == nil || a.AuditLogEntry == nil {
		return false, nil
	}
	guildID := a.GuildID
	if guildID == 0 && evt.GS != nil {
		guildID = evt.GS.ID
	}
	e, ok := FromAuditEntry(guildID, a.AuditLogEntry)
	if !ok {
		return false, nil
	}
	if evt.GS != nil {
		e.GuildName = evt.GS.Name
	}
	e.UserName = userName(guildID, e.UserID)
	e.ModName = userName(guildID, e.ModID)

	if IsPeer() {
		queueForHub(e)
		return false, nil
	}
	e.Source = selfName()
	return false, Publish(evt.Context(), e)
}

func userName(guildID, userID int64) string {
	if userID == 0 {
		return ""
	}
	if ms, err := bot.GetMember(guildID, userID); err == nil && ms != nil {
		return ms.User.String()
	}
	if u, err := common.BotSession.User(userID); err == nil && u != nil {
		return u.String()
	}
	return ""
}

func selfName() string {
	if common.BotUser != nil && common.BotUser.Username != "" {
		return common.BotUser.Username
	}
	return HubSourceDefault
}

// ---- hub: publishing ----

// Publish stores an event and, if it's new, posts it to every feed (and to
// the server's log channel while Halo is covering for it).
func Publish(ctx context.Context, e *Event) error {
	saved, err := SaveEvent(ctx, e)
	if err != nil || !saved {
		return err
	}
	go fanOutFunc(e)
	return nil
}

// Swapped out in tests.
var (
	fanOutFunc = fanOut
	send       = sendToDiscord
	inGuild    = func(guildID int64) bool { return bot.State.GetGuild(guildID) != nil }
)

func sendToDiscord(channelID int64, embed *discordgo.MessageEmbed, content string) error {
	_, err := common.BotSession.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
		Content:         content,
		Embeds:          []*discordgo.MessageEmbed{embed},
		AllowedMentions: discordgo.AllowedMentions{},
	})
	return err
}

func fanOut(e *Event) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	embed := EventEmbed(e)

	targets, err := feedTargets(ctx)
	if err != nil {
		logger.WithError(err).Error("Halo Network: loading feeds")
	}
	for _, t := range targets {
		if !t.Shows(e.Kind) {
			continue
		}
		if err := send(t.FeedChannel, embed, ""); err != nil {
			logger.WithError(err).WithField("guild", t.GuildID).Warn("Halo Network: posting to feed")
		}
	}

	// While Halo covers for a peer that's down, it keeps the server's mod log.
	if cov, err := CoverageFor(ctx, e.GuildID); err == nil && cov != nil && cov.Covering {
		if gs, err := GetGuildSettings(ctx, e.GuildID); err == nil && gs.LogChannel != 0 {
			logged := *embed
			logged.Footer = &discordgo.MessageEmbedFooter{Text: fmt.Sprintf("Logged by Halo while %s is offline", cov.Peer.Name)}
			if err := send(gs.LogChannel, &logged, ""); err != nil {
				logger.WithError(err).WithField("guild", e.GuildID).Warn("Halo Network: posting to coverage log")
			}
		}
	}
}

// ---- hub: watching peers ----

func hubMonitorLoop() {
	tick := time.NewTicker(HeartbeatEvery)
	defer tick.Stop()
	lastPrune := time.Time{}
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		checkPeers(ctx, time.Now())
		if time.Since(lastPrune) > time.Hour {
			if err := pruneEvents(ctx); err != nil {
				logger.WithError(err).Error("Halo Network: pruning events")
			}
			lastPrune = time.Now()
		}
		cancel()
	}
}

// checkPeers notices peers going offline or coming back, and tells staff
// in the servers Halo covers.
func checkPeers(ctx context.Context, now time.Time) {
	peers, err := AllPeers(ctx)
	if err != nil {
		logger.WithError(err).Error("Halo Network: loading peers")
		return
	}
	for _, p := range peers {
		up := p.Up(now)
		if up == p.Online {
			continue
		}
		if err := setPeerOnline(ctx, p.ID, up); err != nil {
			logger.WithError(err).Error("Halo Network: saving peer status")
			continue
		}
		if !p.Enabled {
			continue // switched off on the owner panel: no alerts
		}
		logger.Infof("Halo Network: %s is now %s", p.Name, map[bool]string{true: "online", false: "offline"}[up])
		announce(ctx, p, up, now)
	}
}

func announce(ctx context.Context, p *Peer, up bool, now time.Time) {
	me := selfName()
	for _, guildID := range p.Guilds {
		if !inGuild(guildID) {
			continue // Halo isn't in this server, so it can't cover it
		}
		gs, err := GetGuildSettings(ctx, guildID)
		if err != nil {
			continue
		}
		ch := gs.AlertChannel
		if ch == 0 {
			ch = gs.LogChannel
		}
		if ch == 0 {
			continue
		}
		cov, _ := coverageAt(ctx, guildID, now)
		var embed *discordgo.MessageEmbed
		switch {
		case !up && cov != nil && cov.Covering:
			desc := fmt.Sprintf("%s hasn't checked in for 2 minutes. **%s is covering** until it's back:\n• %s's moderation commands are on\n• Ban Sync keeps running",
				p.Name, me, me)
			if gs.LogChannel != 0 {
				desc += fmt.Sprintf("\n• Moderation actions are logged in <#%d>", gs.LogChannel)
			}
			embed = &discordgo.MessageEmbed{Title: fmt.Sprintf("⚠️ %s is offline", p.Name), Description: desc, Color: 0xE67E22}
		case up:
			embed = &discordgo.MessageEmbed{Title: fmt.Sprintf("✅ %s is back online", p.Name),
				Description: fmt.Sprintf("%s is standing by again. Its moderation commands are paused while %s is up.", me, p.Name), Color: 0x2ECC71}
		default:
			continue // another peer is still up in this server
		}
		embed.Timestamp = time.Now().Format(time.RFC3339)
		embed.Footer = &discordgo.MessageEmbedFooter{Text: "Halo Network"}
		if err := send(ch, embed, ""); err != nil {
			logger.WithError(err).WithField("guild", guildID).Warn("Halo Network: posting alert")
		}
	}
}

// ---- hub: pausing moderation commands while a peer is up ----

// Commands in the moderation category that aren't moderation actions, so
// stay usable while a peer is up.
var notPaused = map[string]bool{"SyncBans": true, "SyncCurrentBans": true, "SetupBan": true, "StaffAlerts": true}

func standbyHook(data *dcmd.Data, cmd *commands.YAGCommand) string {
	if data.GuildData == nil || cmd.CmdCategory != commands.CategoryModeration || notPaused[cmd.Name] {
		return ""
	}
	if common.IsOwner(data.Author.ID) {
		return "" // the bot owners can always use them
	}
	cov, err := CoverageFor(data.Context(), data.GuildData.GS.ID)
	if err != nil || cov == nil || cov.Covering {
		return ""
	}
	return fmt.Sprintf("**%s** handles moderation in this server, so %s's moderation commands are paused. They turn on automatically if %s goes offline.",
		cov.Peer.Name, selfName(), cov.Peer.Name)
}

// ---- peer: reporting to the hub ----

var httpClient = &http.Client{Timeout: 15 * time.Second}

// hubError is a refusal from the hub that retrying won't fix.
type hubError struct{ status int }

func (e hubError) Error() string { return fmt.Sprintf("hub refused: HTTP %d", e.status) }

func postToHub(ctx context.Context, path string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	url := strings.TrimRight(strings.TrimSpace(confHubURL.GetString()), "/") + "/halonet/api/" + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(confKey.GetString()))
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return fmt.Errorf("hub busy: HTTP %d", resp.StatusCode)
	}
	return hubError{resp.StatusCode}
}

// HeartbeatBody is what a peer sends every 30 seconds.
type HeartbeatBody struct {
	Version string       `json:"version"`
	Guilds  []GuildBrief `json:"guilds"`
}

type GuildBrief struct {
	ID   int64  `json:"id,string"`
	Name string `json:"name"`
}

func localGuilds() []GuildBrief {
	var out []GuildBrief
	if bot.ShardManager == nil {
		return out
	}
	for i := 0; i < bot.ShardManager.GetNumShards(); i++ {
		for _, g := range bot.State.GetShardGuilds(int64(i)) {
			out = append(out, GuildBrief{ID: g.ID, Name: g.Name})
		}
	}
	return out
}

func peerHeartbeatLoop() {
	tick := time.NewTicker(HeartbeatEvery)
	defer tick.Stop()
	warned := false
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err := postToHub(ctx, "heartbeat", HeartbeatBody{Version: common.VERSION, Guilds: localGuilds()})
		cancel()
		if err != nil && !warned {
			logger.WithError(err).Warn("Halo Network: can't reach the hub; it will cover for this bot after 2 minutes")
			warned = true
		} else if err == nil && warned {
			logger.Info("Halo Network: reaching the hub again")
			warned = false
		}
		select {
		case <-stop:
			return
		case <-tick.C:
		}
	}
}

var forwardQueue = make(chan *Event, 1000)

func queueForHub(e *Event) {
	select {
	case forwardQueue <- e:
	default:
		logger.Warn("Halo Network: queue full, dropping an event")
	}
}

func peerForwardLoop() {
	for {
		var e *Event
		select {
		case <-stop:
			return
		case e = <-forwardQueue:
		}
		for attempt, wait := 0, 5*time.Second; attempt < 6; attempt, wait = attempt+1, wait*2 {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			err := postToHub(ctx, "event", e)
			cancel()
			if err == nil {
				break
			}
			if _, refused := err.(hubError); refused {
				logger.WithError(err).Warn("Halo Network: hub refused an event")
				break
			}
			select {
			case <-stop:
				return
			case <-time.After(wait):
			}
		}
	}
}
