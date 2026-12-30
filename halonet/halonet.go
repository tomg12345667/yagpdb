// Package halonet is Halo Network: it links YAGPDB instances together.
//
// One instance is the hub (Halo). Any other YAGPDB instance running this
// plugin can be a peer by setting YAGPDB_HALONET_HUB_URL and
// YAGPDB_HALONET_KEY. A peer checks in with the hub every 30 seconds with
// its server list, and reports every ban, unban, kick and timeout in its
// servers (read from Discord's audit log, so it doesn't matter who or what
// made them).
//
// The hub:
//   - posts every moderation action across the network as live embeds in
//     each server's feed channel (servers opt in to receiving a feed);
//   - covers for a peer that stops checking in: in servers where Halo is
//     also a member, it alerts staff, logs moderation actions, and turns
//     on its own moderation commands until the peer is back.
//
// Halo only reads: it never bans, kicks or undoes anything because of what
// another instance reports.
package halonet

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"emperror.dev/errors"
	"github.com/botlabs-gg/yagpdb/v2/common"
	"github.com/botlabs-gg/yagpdb/v2/common/config"
	"github.com/botlabs-gg/yagpdb/v2/lib/discordgo"
	"github.com/lib/pq"
)

var logger = common.GetPluginLogger(&Plugin{})

var (
	confHubURL = config.RegisterOption("yagpdb.halonet.hub_url", "Halo Network: the hub's dashboard address, e.g. https://yag.ringnet.org. Set this (and the key) to make this instance a peer.", "")
	confKey    = config.RegisterOption("yagpdb.halonet.key", "Halo Network: this instance's key, from the hub's owner panel", "")
)

type Plugin struct{}

func (p *Plugin) PluginInfo() *common.PluginInfo {
	return &common.PluginInfo{
		Name:     "Halo Network",
		SysName:  "halonet",
		Category: common.PluginCategoryModeration,
	}
}

func RegisterPlugin() {
	common.InitSchemas("halonet", DBSchemas...)
	common.RegisterPlugin(&Plugin{})
}

// IsPeer reports whether this instance reports to a hub.
func IsPeer() bool {
	return strings.TrimSpace(confHubURL.GetString()) != "" && strings.TrimSpace(confKey.GetString()) != ""
}

var DBSchemas = []string{`
CREATE TABLE IF NOT EXISTS halonet_peers (
	id BIGSERIAL PRIMARY KEY,
	name TEXT NOT NULL,
	key_hash TEXT NOT NULL UNIQUE,
	enabled BOOLEAN NOT NULL DEFAULT true,
	online BOOLEAN NOT NULL DEFAULT false,
	last_seen TIMESTAMP WITH TIME ZONE,
	version TEXT NOT NULL DEFAULT '',
	guilds BIGINT[] NOT NULL DEFAULT '{}',
	guild_names JSONB NOT NULL DEFAULT '{}',
	created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now()
);
`, `
CREATE INDEX IF NOT EXISTS halonet_peers_guilds_idx ON halonet_peers USING GIN (guilds);
`, `
CREATE TABLE IF NOT EXISTS halonet_events (
	id BIGSERIAL PRIMARY KEY,
	guild_id BIGINT NOT NULL,
	guild_name TEXT NOT NULL DEFAULT '',
	source TEXT NOT NULL DEFAULT '',
	entry_id BIGINT NOT NULL DEFAULT 0,
	kind TEXT NOT NULL,
	user_id BIGINT NOT NULL,
	user_name TEXT NOT NULL DEFAULT '',
	mod_id BIGINT NOT NULL DEFAULT 0,
	mod_name TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	until TIMESTAMP WITH TIME ZONE,
	created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now()
);
`, `
-- The same audit log entry can be reported by Halo and a peer in the same server.
CREATE UNIQUE INDEX IF NOT EXISTS halonet_events_entry_idx ON halonet_events(guild_id, entry_id) WHERE entry_id <> 0;
`, `
CREATE INDEX IF NOT EXISTS halonet_events_created_idx ON halonet_events(created_at);
`, `
CREATE TABLE IF NOT EXISTS halonet_guilds (
	guild_id BIGINT PRIMARY KEY,
	feed_channel BIGINT NOT NULL DEFAULT 0,
	feed_kinds TEXT[] NOT NULL DEFAULT '{ban,unban,kick,timeout,untimeout}',
	alert_channel BIGINT NOT NULL DEFAULT 0,
	log_channel BIGINT NOT NULL DEFAULT 0,
	updated_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now()
);
`}

// Event kinds.
const (
	KindBan       = "ban"
	KindUnban     = "unban"
	KindKick      = "kick"
	KindTimeout   = "timeout"
	KindUntimeout = "untimeout"
)

var AllKinds = []string{KindBan, KindUnban, KindKick, KindTimeout, KindUntimeout}

func validKind(k string) bool {
	for _, v := range AllKinds {
		if v == k {
			return true
		}
	}
	return false
}

// KindLabel is a kind's name for people.
func KindLabel(k string) string {
	switch k {
	case KindBan:
		return "Bans"
	case KindUnban:
		return "Unbans"
	case KindKick:
		return "Kicks"
	case KindTimeout:
		return "Timeouts"
	case KindUntimeout:
		return "Timeouts removed"
	}
	return k
}

const (
	EventRetention   = 30 * 24 * time.Hour
	HeartbeatEvery   = 30 * time.Second
	OfflineAfter     = 2 * time.Minute // a peer missing this long is covered for
	MaxPeerGuilds    = 2500
	maxNameLen       = 100
	maxReasonLen     = 1000
	keyPrefix        = "hnk_"
	HubSourceDefault = "Halo"
)

// Event is one moderation action somewhere on the network. IDs are strings
// in JSON so peers in any language can send them safely.
type Event struct {
	ID        int64      `json:"-"`
	GuildID   int64      `json:"guild_id,string"`
	GuildName string     `json:"guild_name"`
	Source    string     `json:"-"`
	EntryID   int64      `json:"entry_id,string"`
	Kind      string     `json:"kind"`
	UserID    int64      `json:"user_id,string"`
	UserName  string     `json:"user_name"`
	ModID     int64      `json:"mod_id,string"`
	ModName   string     `json:"mod_name"`
	Reason    string     `json:"reason"`
	Until     *time.Time `json:"until,omitempty"`
	CreatedAt time.Time  `json:"-"`
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > n {
		return string([]rune(s)[:n-1]) + "…"
	}
	return s
}

// Clean trims and limits what a peer sent, and checks it makes sense.
func (e *Event) Clean() error {
	e.GuildName = clip(e.GuildName, maxNameLen)
	e.UserName = clip(e.UserName, maxNameLen)
	e.ModName = clip(e.ModName, maxNameLen)
	e.Reason = clip(e.Reason, maxReasonLen)
	if !validKind(e.Kind) {
		return fmt.Errorf("unknown kind %q", e.Kind)
	}
	if e.GuildID <= 0 || e.UserID <= 0 || e.EntryID < 0 || e.ModID < 0 {
		return errors.New("guild_id and user_id are required")
	}
	if e.Kind != KindTimeout {
		e.Until = nil
	}
	return nil
}

// FromAuditEntry turns a Discord audit log entry into an event, or false
// for entries that aren't bans, unbans, kicks or timeouts.
func FromAuditEntry(guildID int64, a *discordgo.AuditLogEntry) (*Event, bool) {
	if a == nil || a.ActionType == nil || a.TargetID == 0 {
		return nil, false
	}
	e := &Event{GuildID: guildID, EntryID: a.ID, UserID: a.TargetID, ModID: a.UserID, Reason: a.Reason}
	switch *a.ActionType {
	case discordgo.AuditLogActionMemberBanAdd:
		e.Kind = KindBan
	case discordgo.AuditLogActionMemberBanRemove:
		e.Kind = KindUnban
	case discordgo.AuditLogActionMemberKick:
		e.Kind = KindKick
	case discordgo.AuditLogActionMemberUpdate:
		found := false
		for _, c := range a.Changes {
			if c == nil || c.Key == nil || *c.Key != discordgo.AuditLogChangeKeyCommunicationDisabledUntil {
				continue
			}
			found = true
			if s, ok := c.NewValue.(string); ok && s != "" {
				e.Kind = KindTimeout
				if t, err := time.Parse(time.RFC3339, s); err == nil {
					e.Until = &t
				}
			} else if c.OldValue != nil {
				e.Kind = KindUntimeout
			} else {
				return nil, false
			}
		}
		if !found {
			return nil, false
		}
	default:
		return nil, false
	}
	return e, true
}

// ---- events ----

// SaveEvent stores an event; false if this audit log entry was already reported.
func SaveEvent(ctx context.Context, e *Event) (bool, error) {
	err := common.PQ.QueryRowContext(ctx, `INSERT INTO halonet_events
	(guild_id, guild_name, source, entry_id, kind, user_id, user_name, mod_id, mod_name, reason, until)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (guild_id, entry_id) WHERE entry_id <> 0 DO NOTHING
RETURNING id, created_at`, e.GuildID, e.GuildName, e.Source, e.EntryID, e.Kind, e.UserID, e.UserName, e.ModID, e.ModName,
		e.Reason, e.Until).Scan(&e.ID, &e.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, errors.WithMessage(err, "save network event")
	}
	return true, nil
}

// RecentEvents returns the newest events, optionally for one server.
func RecentEvents(ctx context.Context, guildID int64, limit int) ([]*Event, error) {
	q := `SELECT id, guild_id, guild_name, source, entry_id, kind, user_id, user_name, mod_id, mod_name, reason, until, created_at
FROM halonet_events`
	args := []any{limit}
	if guildID != 0 {
		q += ` WHERE guild_id = $2`
		args = append(args, guildID)
	}
	rows, err := common.PQ.QueryContext(ctx, q+` ORDER BY id DESC LIMIT $1`, args...)
	if err != nil {
		return nil, errors.WithMessage(err, "load network events")
	}
	defer rows.Close()
	var out []*Event
	for rows.Next() {
		e := &Event{}
		var until sql.NullTime
		if err := rows.Scan(&e.ID, &e.GuildID, &e.GuildName, &e.Source, &e.EntryID, &e.Kind, &e.UserID, &e.UserName,
			&e.ModID, &e.ModName, &e.Reason, &until, &e.CreatedAt); err != nil {
			return nil, err
		}
		if until.Valid {
			e.Until = &until.Time
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func pruneEvents(ctx context.Context) error {
	_, err := common.PQ.ExecContext(ctx, `DELETE FROM halonet_events WHERE created_at < $1`, time.Now().Add(-EventRetention))
	return err
}

// ---- server settings ----

// GuildSettings is a server's Halo Network settings on the hub.
type GuildSettings struct {
	GuildID      int64
	FeedChannel  int64    // live feed of the whole network; 0 = off
	FeedKinds    []string // which kinds the feed shows
	AlertChannel int64    // "the other bot is down / back" alerts
	LogChannel   int64    // moderation log while Halo is covering
}

func (g *GuildSettings) Shows(kind string) bool {
	for _, k := range g.FeedKinds {
		if k == kind {
			return true
		}
	}
	return false
}

func GetGuildSettings(ctx context.Context, guildID int64) (*GuildSettings, error) {
	g := &GuildSettings{GuildID: guildID, FeedKinds: append([]string(nil), AllKinds...)}
	var kinds pq.StringArray
	err := common.PQ.QueryRowContext(ctx, `SELECT feed_channel, feed_kinds, alert_channel, log_channel FROM halonet_guilds WHERE guild_id = $1`,
		guildID).Scan(&g.FeedChannel, &kinds, &g.AlertChannel, &g.LogChannel)
	if errors.Is(err, sql.ErrNoRows) {
		return g, nil
	}
	if err != nil {
		return nil, errors.WithMessage(err, "load network settings")
	}
	g.FeedKinds = []string(kinds)
	return g, nil
}

func SaveGuildSettings(ctx context.Context, g *GuildSettings) error {
	kinds := []string{}
	for _, k := range g.FeedKinds {
		if validKind(k) {
			kinds = append(kinds, k)
		}
	}
	_, err := common.PQ.ExecContext(ctx, `INSERT INTO halonet_guilds (guild_id, feed_channel, feed_kinds, alert_channel, log_channel, updated_at)
VALUES ($1, $2, $3, $4, $5, now())
ON CONFLICT (guild_id) DO UPDATE SET feed_channel = EXCLUDED.feed_channel, feed_kinds = EXCLUDED.feed_kinds,
	alert_channel = EXCLUDED.alert_channel, log_channel = EXCLUDED.log_channel, updated_at = now()`,
		g.GuildID, g.FeedChannel, pq.StringArray(kinds), g.AlertChannel, g.LogChannel)
	return errors.WithMessage(err, "save network settings")
}

func feedTargets(ctx context.Context) ([]*GuildSettings, error) {
	rows, err := common.PQ.QueryContext(ctx, `SELECT guild_id, feed_channel, feed_kinds FROM halonet_guilds WHERE feed_channel <> 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*GuildSettings
	for rows.Next() {
		g := &GuildSettings{}
		var kinds pq.StringArray
		if err := rows.Scan(&g.GuildID, &g.FeedChannel, &kinds); err != nil {
			return nil, err
		}
		g.FeedKinds = []string(kinds)
		out = append(out, g)
	}
	return out, rows.Err()
}

// ---- peers ----

// Peer is another YAGPDB instance that reports to this hub.
type Peer struct {
	ID         int64
	Name       string
	Enabled    bool
	Online     bool // last status the hub acted on
	LastSeen   *time.Time
	Version    string
	Guilds     []int64
	GuildNames map[string]string
	CreatedAt  time.Time
}

// Up reports whether the peer checked in recently.
func (p *Peer) Up(now time.Time) bool {
	return p.Enabled && p.LastSeen != nil && now.Sub(*p.LastSeen) < OfflineAfter
}

func (p *Peer) GuildName(id int64) string {
	return p.GuildNames[fmt.Sprint(id)]
}

const peerCols = `id, name, enabled, online, last_seen, version, guilds, guild_names, created_at`

func scanPeer(row interface{ Scan(...any) error }) (*Peer, error) {
	p := &Peer{}
	var lastSeen sql.NullTime
	var guilds pq.Int64Array
	var names []byte
	if err := row.Scan(&p.ID, &p.Name, &p.Enabled, &p.Online, &lastSeen, &p.Version, &guilds, &names, &p.CreatedAt); err != nil {
		return nil, err
	}
	if lastSeen.Valid {
		p.LastSeen = &lastSeen.Time
	}
	p.Guilds = []int64(guilds)
	p.GuildNames = map[string]string{}
	_ = json.Unmarshal(names, &p.GuildNames)
	return p, nil
}

func queryPeers(ctx context.Context, where string, args ...any) ([]*Peer, error) {
	rows, err := common.PQ.QueryContext(ctx, `SELECT `+peerCols+` FROM halonet_peers `+where+` ORDER BY id`, args...)
	if err != nil {
		return nil, errors.WithMessage(err, "load peers")
	}
	defer rows.Close()
	var out []*Peer
	for rows.Next() {
		p, err := scanPeer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func AllPeers(ctx context.Context) ([]*Peer, error) { return queryPeers(ctx, "") }

// PeersInGuild returns the enabled peers that report having this server.
func PeersInGuild(ctx context.Context, guildID int64) ([]*Peer, error) {
	return queryPeers(ctx, "WHERE enabled AND $1 = ANY(guilds)", guildID)
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(key)))
	return hex.EncodeToString(sum[:])
}

func newKey() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return keyPrefix + hex.EncodeToString(b), nil
}

// CreatePeer adds a peer and returns its key, which is only shown once.
func CreatePeer(ctx context.Context, name string) (*Peer, string, error) {
	name = clip(name, 50)
	if name == "" {
		return nil, "", errors.New("Give the instance a name.")
	}
	key, err := newKey()
	if err != nil {
		return nil, "", err
	}
	p, err := scanPeer(common.PQ.QueryRowContext(ctx, `INSERT INTO halonet_peers (name, key_hash) VALUES ($1, $2) RETURNING `+peerCols,
		name, hashKey(key)))
	return p, key, errors.WithMessage(err, "create peer")
}

// RegenerateKey replaces a peer's key; the old one stops working at once.
func RegenerateKey(ctx context.Context, id int64) (string, error) {
	key, err := newKey()
	if err != nil {
		return "", err
	}
	res, err := common.PQ.ExecContext(ctx, `UPDATE halonet_peers SET key_hash = $2 WHERE id = $1`, id, hashKey(key))
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", errors.New("That instance was removed.")
	}
	return key, nil
}

func SetPeerEnabled(ctx context.Context, id int64, enabled bool) error {
	_, err := common.PQ.ExecContext(ctx, `UPDATE halonet_peers SET enabled = $2, online = online AND $2 WHERE id = $1`, id, enabled)
	return err
}

func DeletePeer(ctx context.Context, id int64) error {
	_, err := common.PQ.ExecContext(ctx, `DELETE FROM halonet_peers WHERE id = $1`, id)
	return err
}

// PeerByKey finds the enabled peer with this key.
func PeerByKey(ctx context.Context, key string) (*Peer, error) {
	if !strings.HasPrefix(strings.TrimSpace(key), keyPrefix) {
		return nil, nil
	}
	p, err := scanPeer(common.PQ.QueryRowContext(ctx, `SELECT `+peerCols+` FROM halonet_peers WHERE key_hash = $1 AND enabled`, hashKey(key)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

// Heartbeat records a peer checking in with its servers.
func Heartbeat(ctx context.Context, peerID int64, guilds []int64, names map[string]string, version string) error {
	if len(guilds) > MaxPeerGuilds {
		guilds = guilds[:MaxPeerGuilds]
	}
	clean := make(map[string]string, len(names))
	for _, id := range guilds {
		k := fmt.Sprint(id)
		if n, ok := names[k]; ok {
			clean[k] = clip(n, maxNameLen)
		}
	}
	b, _ := json.Marshal(clean)
	_, err := common.PQ.ExecContext(ctx, `UPDATE halonet_peers SET last_seen = now(), guilds = $2, guild_names = $3, version = $4 WHERE id = $1`,
		peerID, pq.Int64Array(guilds), b, clip(version, 40))
	return errors.WithMessage(err, "peer heartbeat")
}

func setPeerOnline(ctx context.Context, id int64, online bool) error {
	_, err := common.PQ.ExecContext(ctx, `UPDATE halonet_peers SET online = $2 WHERE id = $1`, id, online)
	return err
}

// Coverage says who looks after moderation in a server: a peer that is up
// (Halo stands by), or a peer that is down (Halo covers).
type Coverage struct {
	Peer     *Peer
	Covering bool // the peer is down and Halo is covering
}

// CoverageFor returns the server's coverage, or nil when no peer is in it.
func CoverageFor(ctx context.Context, guildID int64) (*Coverage, error) {
	return coverageAt(ctx, guildID, time.Now())
}

func coverageAt(ctx context.Context, guildID int64, now time.Time) (*Coverage, error) {
	peers, err := PeersInGuild(ctx, guildID)
	if err != nil || len(peers) == 0 {
		return nil, err
	}
	// Any peer that's up handles it; otherwise Halo covers.
	for _, p := range peers {
		if p.Up(now) {
			return &Coverage{Peer: p}, nil
		}
	}
	return &Coverage{Peer: peers[0], Covering: true}, nil
}

// ---- embeds ----

var kindStyle = map[string]struct {
	emoji, verb string
	color       int
}{
	KindBan:       {"🔨", "Banned", 0xE74C3C},
	KindUnban:     {"🕊️", "Unbanned", 0x2ECC71},
	KindKick:      {"👢", "Kicked", 0xE67E22},
	KindTimeout:   {"⏳", "Timed out", 0xF1C40F},
	KindUntimeout: {"✅", "Timeout removed", 0x95A5A6},
}

func person(name string, id int64) string {
	if id == 0 {
		return "Unknown"
	}
	if name == "" {
		return fmt.Sprintf("<@%d> (`%d`)", id, id)
	}
	return fmt.Sprintf("%s <@%d> (`%d`)", escapeMarkdown(name), id, id)
}

var markdownEscaper = strings.NewReplacer(`\`, `\\`, "*", `\*`, "_", `\_`, "`", "\\`", "~", `\~`, "|", `\|`, ">", `\>`, "#", `\#`, "@", "@\u200b")

func escapeMarkdown(s string) string { return markdownEscaper.Replace(s) }

// EventEmbed is how an event appears in feeds and logs.
func EventEmbed(e *Event) *discordgo.MessageEmbed {
	st := kindStyle[e.Kind]
	server := e.GuildName
	if server == "" {
		server = fmt.Sprintf("server %d", e.GuildID)
	}
	embed := &discordgo.MessageEmbed{
		Title: fmt.Sprintf("%s %s in %s", st.emoji, st.verb, server),
		Color: st.color,
		Fields: []*discordgo.MessageEmbedField{
			{Name: "User", Value: person(e.UserName, e.UserID), Inline: true},
			{Name: "By", Value: person(e.ModName, e.ModID), Inline: true},
		},
		Timestamp: e.CreatedAt.Format(time.RFC3339),
	}
	if e.Kind == KindTimeout && e.Until != nil {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Until", Value: fmt.Sprintf("<t:%d:f> (<t:%d:R>)", e.Until.Unix(), e.Until.Unix()), Inline: true})
	}
	if e.Kind != KindUntimeout {
		reason := e.Reason
		if reason == "" {
			reason = "No reason given"
		}
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Reason", Value: clip(reason, 1000)})
	}
	src := e.Source
	if src == "" {
		src = HubSourceDefault
	}
	embed.Footer = &discordgo.MessageEmbedFooter{Text: "Halo Network · via " + src}
	return embed
}
