// Package bansync shares bans between servers through ban lists that the bot
// owner creates. Servers join a list with its invite code, choose whether list
// bans are applied automatically or wait for a moderator's approval, and
// whether they cover only current members or everyone on the list.
package bansync

import (
	"context"
	"crypto/rand"
	"database/sql"
	"strings"
	"time"

	"emperror.dev/errors"
	"github.com/botlabs-gg/yagpdb/v2/common"
	"github.com/lib/pq"
)

var logger = common.GetPluginLogger(&Plugin{})

type Plugin struct{}

func (p *Plugin) PluginInfo() *common.PluginInfo {
	return &common.PluginInfo{
		Name:     "Ban Sync",
		SysName:  "bansync",
		Category: common.PluginCategoryModeration,
	}
}

func RegisterPlugin() {
	common.InitSchemas("bansync", DBSchemas...)
	common.RegisterPlugin(&Plugin{})
}

var DBSchemas = []string{`
CREATE TABLE IF NOT EXISTS bansync_lists (
	id BIGSERIAL PRIMARY KEY,
	name TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	invite_code TEXT NOT NULL UNIQUE,
	created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now()
);
`, `
CREATE TABLE IF NOT EXISTS bansync_members (
	list_id BIGINT NOT NULL REFERENCES bansync_lists(id) ON DELETE CASCADE,
	guild_id BIGINT NOT NULL,
	joined_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now(),
	PRIMARY KEY (list_id, guild_id)
);
`, `
CREATE INDEX IF NOT EXISTS bansync_members_guild_idx ON bansync_members(guild_id);
`, `
CREATE TABLE IF NOT EXISTS bansync_entries (
	list_id BIGINT NOT NULL REFERENCES bansync_lists(id) ON DELETE CASCADE,
	user_id BIGINT NOT NULL,
	reason TEXT NOT NULL DEFAULT '',
	source_guild_id BIGINT NOT NULL DEFAULT 0,
	created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now(),
	PRIMARY KEY (list_id, user_id)
);
`, `
CREATE INDEX IF NOT EXISTS bansync_entries_user_idx ON bansync_entries(user_id);
`, `
CREATE TABLE IF NOT EXISTS bansync_guild_configs (
	guild_id BIGINT PRIMARY KEY,
	mode TEXT NOT NULL DEFAULT 'approval',
	scope TEXT NOT NULL DEFAULT 'members',
	approval_channel BIGINT NOT NULL DEFAULT 0,
	share_bans BOOLEAN NOT NULL DEFAULT true,
	share_unbans BOOLEAN NOT NULL DEFAULT true,
	updated_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now()
);
`, `
CREATE TABLE IF NOT EXISTS bansync_ignores (
	guild_id BIGINT NOT NULL,
	user_id BIGINT NOT NULL,
	created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now(),
	PRIMARY KEY (guild_id, user_id)
);
`, `
CREATE TABLE IF NOT EXISTS bansync_pending (
	guild_id BIGINT NOT NULL,
	user_id BIGINT NOT NULL,
	kind TEXT NOT NULL,
	list_id BIGINT NOT NULL,
	channel_id BIGINT NOT NULL DEFAULT 0,
	message_id BIGINT NOT NULL DEFAULT 0,
	created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now(),
	PRIMARY KEY (guild_id, user_id, kind)
);
`, `
-- Which bot acts for a server: Halo, or the standalone Ban Sync bot.
ALTER TABLE bansync_guild_configs ADD COLUMN IF NOT EXISTS handler TEXT NOT NULL DEFAULT 'halo';
`, `
ALTER TABLE bansync_guild_configs ADD COLUMN IF NOT EXISTS approver_roles BIGINT[] NOT NULL DEFAULT '{}';
`, `
ALTER TABLE bansync_entries ADD COLUMN IF NOT EXISTS moderator TEXT NOT NULL DEFAULT '';
`, `
-- A staff server that gets this server's cards, alerts and (optionally) ban log.
ALTER TABLE bansync_guild_configs ADD COLUMN IF NOT EXISTS staff_guild BIGINT NOT NULL DEFAULT 0;
`, `
ALTER TABLE bansync_guild_configs ADD COLUMN IF NOT EXISTS staff_channel BIGINT NOT NULL DEFAULT 0;
`, `
ALTER TABLE bansync_guild_configs ADD COLUMN IF NOT EXISTS staff_roles BIGINT[] NOT NULL DEFAULT '{}';
`, `
ALTER TABLE bansync_guild_configs ADD COLUMN IF NOT EXISTS staff_ban_log BOOLEAN NOT NULL DEFAULT false;
`, `
CREATE INDEX IF NOT EXISTS bansync_guild_configs_staff_idx ON bansync_guild_configs(staff_guild) WHERE staff_guild <> 0;
`}

const (
	ModeAuto     = "auto"
	ModeApproval = "approval"
	// ModeAlert is for servers where the bot has no moderator permissions: it
	// only warns the moderators when someone on a list is a member.
	ModeAlert = "alert"
	// ModeSendOnly shares the server's bans to its lists but never applies,
	// requests or alerts about bans from them.
	ModeSendOnly = "sendonly"

	ScopeMembers = "members"
	ScopeAll     = "all"

	pendingBan   = "ban"
	pendingUnban = "unban"
	pendingAlert = "alert"

	// HandlerHalo and HandlerLite say which bot acts for a server. The
	// standalone Ban Sync bot uses the same tables and writes "lite".
	HandlerHalo = "halo"
	HandlerLite = "lite"
)

type List struct {
	ID          int64
	Name        string
	Description string
	InviteCode  string
	CreatedAt   time.Time

	// Filled by listing queries.
	Servers int
	Bans    int
}

type Entry struct {
	ListID        int64
	UserID        int64
	Reason        string
	SourceGuildID int64
	CreatedAt     time.Time
	Moderator     string // who banned them, when known
}

type GuildConfig struct {
	GuildID         int64
	Mode            string
	Scope           string
	ApprovalChannel int64
	ShareBans       bool
	ShareUnbans     bool
	Handler         string
	ApproverRoles   []int64

	// Staff server link: cards and alerts go to StaffChannel (in StaffGuild)
	// instead of ApprovalChannel, StaffRoles there may press the buttons, and
	// with StaffBanLog every ban made in this server is logged there too.
	StaffGuild   int64
	StaffChannel int64
	StaffRoles   []int64
	StaffBanLog  bool
}

func defaultGuildConfig(guildID int64) *GuildConfig {
	return &GuildConfig{GuildID: guildID, Mode: ModeApproval, Scope: ScopeMembers, ShareBans: true, ShareUnbans: true,
		Handler: HandlerHalo, ApproverRoles: []int64{}, StaffRoles: []int64{}}
}

func (c *GuildConfig) Normalize() {
	if c.Mode != ModeAuto && c.Mode != ModeAlert && c.Mode != ModeSendOnly {
		c.Mode = ModeApproval
	}
	if c.Scope != ScopeAll {
		c.Scope = ScopeMembers
	}
	if c.Handler != HandlerLite {
		c.Handler = HandlerHalo
	}
	if c.ApproverRoles == nil {
		c.ApproverRoles = []int64{}
	}
	if c.StaffRoles == nil {
		c.StaffRoles = []int64{}
	}
	if c.StaffGuild == 0 || c.StaffChannel == 0 {
		c.StaffGuild, c.StaffChannel, c.StaffRoles, c.StaffBanLog = 0, 0, []int64{}, false
	}
}

// HasStaffLink reports whether this server sends its cards and alerts to a staff server.
func (c *GuildConfig) HasStaffLink() bool {
	return c.StaffGuild != 0 && c.StaffChannel != 0
}

// ClearStaffLink stops sending anything to the staff server.
func (c *GuildConfig) ClearStaffLink() {
	c.StaffGuild, c.StaffChannel, c.StaffRoles, c.StaffBanLog = 0, 0, []int64{}, false
}

// Receives reports whether bans from the lists reach this server at all.
func (c *GuildConfig) Receives() bool {
	return c.Mode != ModeSendOnly
}

// HaloHandles reports whether Halo, rather than the Ban Sync bot, acts for this server.
func (c *GuildConfig) HaloHandles() bool {
	return c.Handler != HandlerLite
}

// ---- guild config ----

func GetGuildConfig(ctx context.Context, guildID int64) (*GuildConfig, error) {
	c := defaultGuildConfig(guildID)
	var roles, staffRoles pq.Int64Array
	err := common.PQ.QueryRowContext(ctx, `SELECT mode, scope, approval_channel, share_bans, share_unbans, handler, approver_roles,
	staff_guild, staff_channel, staff_roles, staff_ban_log
FROM bansync_guild_configs WHERE guild_id = $1`, guildID).Scan(&c.Mode, &c.Scope, &c.ApprovalChannel, &c.ShareBans, &c.ShareUnbans,
		&c.Handler, &roles, &c.StaffGuild, &c.StaffChannel, &staffRoles, &c.StaffBanLog)
	if err == sql.ErrNoRows {
		return c, nil
	}
	if err != nil {
		return nil, errors.WithMessage(err, "load ban sync config")
	}
	c.ApproverRoles = []int64(roles)
	c.StaffRoles = []int64(staffRoles)
	c.Normalize()
	return c, nil
}

func SaveGuildConfig(ctx context.Context, c *GuildConfig) error {
	c.Normalize()
	_, err := common.PQ.ExecContext(ctx, `INSERT INTO bansync_guild_configs
	(guild_id, mode, scope, approval_channel, share_bans, share_unbans, handler, approver_roles,
	staff_guild, staff_channel, staff_roles, staff_ban_log, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, now())
ON CONFLICT (guild_id) DO UPDATE SET mode = EXCLUDED.mode, scope = EXCLUDED.scope,
	approval_channel = EXCLUDED.approval_channel, share_bans = EXCLUDED.share_bans,
	share_unbans = EXCLUDED.share_unbans, handler = EXCLUDED.handler,
	approver_roles = EXCLUDED.approver_roles, staff_guild = EXCLUDED.staff_guild,
	staff_channel = EXCLUDED.staff_channel, staff_roles = EXCLUDED.staff_roles,
	staff_ban_log = EXCLUDED.staff_ban_log, updated_at = now()`,
		c.GuildID, c.Mode, c.Scope, c.ApprovalChannel, c.ShareBans, c.ShareUnbans, c.Handler, pq.Int64Array(c.ApproverRoles),
		c.StaffGuild, c.StaffChannel, pq.Int64Array(c.StaffRoles), c.StaffBanLog)
	return errors.WithMessage(err, "save ban sync config")
}

// StaffLinks returns the servers that send their cards and alerts to this staff server.
func StaffLinks(ctx context.Context, staffGuild int64) ([]*GuildConfig, error) {
	rows, err := common.PQ.QueryContext(ctx, `SELECT guild_id FROM bansync_guild_configs WHERE staff_guild = $1 ORDER BY guild_id`, staffGuild)
	if err != nil {
		return nil, errors.WithMessage(err, "load staff links")
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()

	out := make([]*GuildConfig, 0, len(ids))
	for _, id := range ids {
		c, err := GetGuildConfig(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// ---- lists ----

const listColumns = `l.id, l.name, l.description, l.invite_code, l.created_at,
	(SELECT count(*) FROM bansync_members m WHERE m.list_id = l.id),
	(SELECT count(*) FROM bansync_entries e WHERE e.list_id = l.id)`

func scanLists(rows *sql.Rows, err error) ([]*List, error) {
	if err != nil {
		return nil, errors.WithMessage(err, "query ban lists")
	}
	defer rows.Close()

	lists := make([]*List, 0)
	for rows.Next() {
		l := &List{}
		if err := rows.Scan(&l.ID, &l.Name, &l.Description, &l.InviteCode, &l.CreatedAt, &l.Servers, &l.Bans); err != nil {
			return nil, errors.WithMessage(err, "scan ban list")
		}
		lists = append(lists, l)
	}
	return lists, rows.Err()
}

func AllLists(ctx context.Context) ([]*List, error) {
	return scanLists(common.PQ.QueryContext(ctx, `SELECT `+listColumns+` FROM bansync_lists l ORDER BY l.id`))
}

// GuildLists returns the lists a server has joined.
func GuildLists(ctx context.Context, guildID int64) ([]*List, error) {
	return scanLists(common.PQ.QueryContext(ctx, `SELECT `+listColumns+` FROM bansync_lists l
JOIN bansync_members gm ON gm.list_id = l.id AND gm.guild_id = $1 ORDER BY l.id`, guildID))
}

func GetList(ctx context.Context, id int64) (*List, error) {
	lists, err := scanLists(common.PQ.QueryContext(ctx, `SELECT `+listColumns+` FROM bansync_lists l WHERE l.id = $1`, id))
	if err != nil || len(lists) == 0 {
		return nil, err
	}
	return lists[0], nil
}

func ListByCode(ctx context.Context, code string) (*List, error) {
	lists, err := scanLists(common.PQ.QueryContext(ctx, `SELECT `+listColumns+` FROM bansync_lists l WHERE l.invite_code = $1`,
		normalizeCode(code)))
	if err != nil || len(lists) == 0 {
		return nil, err
	}
	return lists[0], nil
}

func CreateList(ctx context.Context, name, description string) (*List, error) {
	for attempt := 0; attempt < 5; attempt++ {
		l := &List{Name: name, Description: description, InviteCode: newInviteCode()}
		err := common.PQ.QueryRowContext(ctx, `INSERT INTO bansync_lists (name, description, invite_code)
VALUES ($1, $2, $3) RETURNING id, created_at`, l.Name, l.Description, l.InviteCode).Scan(&l.ID, &l.CreatedAt)
		if isUniqueViolation(err) {
			continue
		}
		return l, errors.WithMessage(err, "create ban list")
	}
	return nil, errors.New("could not generate a unique invite code")
}

func UpdateList(ctx context.Context, id int64, name, description string) error {
	_, err := common.PQ.ExecContext(ctx, `UPDATE bansync_lists SET name = $2, description = $3 WHERE id = $1`, id, name, description)
	return errors.WithMessage(err, "update ban list")
}

func RegenerateCode(ctx context.Context, id int64) error {
	for attempt := 0; attempt < 5; attempt++ {
		_, err := common.PQ.ExecContext(ctx, `UPDATE bansync_lists SET invite_code = $2 WHERE id = $1`, id, newInviteCode())
		if isUniqueViolation(err) {
			continue
		}
		return errors.WithMessage(err, "regenerate invite code")
	}
	return errors.New("could not generate a unique invite code")
}

func DeleteList(ctx context.Context, id int64) error {
	_, err := common.PQ.ExecContext(ctx, `DELETE FROM bansync_lists WHERE id = $1`, id)
	return errors.WithMessage(err, "delete ban list")
}

// ---- membership ----

func JoinList(ctx context.Context, listID, guildID int64) (joined bool, err error) {
	res, err := common.PQ.ExecContext(ctx, `INSERT INTO bansync_members (list_id, guild_id) VALUES ($1, $2)
ON CONFLICT DO NOTHING`, listID, guildID)
	if err != nil {
		return false, errors.WithMessage(err, "join ban list")
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func LeaveList(ctx context.Context, listID, guildID int64) error {
	_, err := common.PQ.ExecContext(ctx, `DELETE FROM bansync_members WHERE list_id = $1 AND guild_id = $2`, listID, guildID)
	return errors.WithMessage(err, "leave ban list")
}

func ListGuilds(ctx context.Context, listID int64) ([]int64, error) {
	return queryIDs(ctx, `SELECT guild_id FROM bansync_members WHERE list_id = $1 ORDER BY joined_at`, listID)
}

func GuildInAnyList(ctx context.Context, guildID int64) (bool, error) {
	var exists bool
	err := common.PQ.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM bansync_members WHERE guild_id = $1)`, guildID).Scan(&exists)
	return exists, err
}

// ---- entries ----

func scanEntries(rows *sql.Rows, err error) ([]*Entry, error) {
	if err != nil {
		return nil, errors.WithMessage(err, "query ban list entries")
	}
	defer rows.Close()

	entries := make([]*Entry, 0)
	for rows.Next() {
		e := &Entry{}
		if err := rows.Scan(&e.ListID, &e.UserID, &e.Reason, &e.SourceGuildID, &e.CreatedAt, &e.Moderator); err != nil {
			return nil, errors.WithMessage(err, "scan ban list entry")
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

const entryColumns = `list_id, user_id, reason, source_guild_id, created_at, moderator`

// AddEntry puts a user on a list. inserted is false when they were already on it.
func AddEntry(ctx context.Context, e *Entry) (inserted bool, err error) {
	res, err := common.PQ.ExecContext(ctx, `INSERT INTO bansync_entries (list_id, user_id, reason, source_guild_id, moderator)
VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`, e.ListID, e.UserID, e.Reason, e.SourceGuildID, e.Moderator)
	if err != nil {
		return false, errors.WithMessage(err, "add ban list entry")
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func RemoveEntry(ctx context.Context, listID, userID int64) (removed bool, err error) {
	res, err := common.PQ.ExecContext(ctx, `DELETE FROM bansync_entries WHERE list_id = $1 AND user_id = $2`, listID, userID)
	if err != nil {
		return false, errors.WithMessage(err, "remove ban list entry")
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func GetEntry(ctx context.Context, listID, userID int64) (*Entry, error) {
	entries, err := scanEntries(common.PQ.QueryContext(ctx, `SELECT `+entryColumns+` FROM bansync_entries
WHERE list_id = $1 AND user_id = $2`, listID, userID))
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	return entries[0], nil
}

func ListEntries(ctx context.Context, listID int64, limit int) ([]*Entry, error) {
	return scanEntries(common.PQ.QueryContext(ctx, `SELECT `+entryColumns+` FROM bansync_entries
WHERE list_id = $1 ORDER BY created_at DESC LIMIT $2`, listID, limit))
}

// EntriesForGuild returns the entries a server should apply: everything on
// its lists that it has not chosen to ignore, one row per user.
func EntriesForGuild(ctx context.Context, guildID int64, limit int) ([]*Entry, error) {
	return scanEntries(common.PQ.QueryContext(ctx, `SELECT DISTINCT ON (e.user_id) e.list_id, e.user_id, e.reason, e.source_guild_id, e.created_at, e.moderator
FROM bansync_entries e
JOIN bansync_members m ON m.list_id = e.list_id AND m.guild_id = $1
WHERE NOT EXISTS (SELECT 1 FROM bansync_ignores i WHERE i.guild_id = $1 AND i.user_id = e.user_id)
ORDER BY e.user_id, e.created_at LIMIT $2`, guildID, limit))
}

// EntryForGuildUser finds a list entry for this user on any of the server's lists.
func EntryForGuildUser(ctx context.Context, guildID, userID int64) (*Entry, error) {
	entries, err := scanEntries(common.PQ.QueryContext(ctx, `SELECT e.list_id, e.user_id, e.reason, e.source_guild_id, e.created_at, e.moderator
FROM bansync_entries e
JOIN bansync_members m ON m.list_id = e.list_id AND m.guild_id = $1
WHERE e.user_id = $2 ORDER BY e.created_at LIMIT 1`, guildID, userID))
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	return entries[0], nil
}

// GuildEntriesForUser returns every entry for this user on the server's lists.
func GuildEntriesForUser(ctx context.Context, guildID, userID int64) ([]*Entry, error) {
	return scanEntries(common.PQ.QueryContext(ctx, `SELECT e.list_id, e.user_id, e.reason, e.source_guild_id, e.created_at, e.moderator
FROM bansync_entries e
JOIN bansync_members m ON m.list_id = e.list_id AND m.guild_id = $1
WHERE e.user_id = $2`, guildID, userID))
}

// ---- ignores ----

func IgnoreUser(ctx context.Context, guildID, userID int64) error {
	_, err := common.PQ.ExecContext(ctx, `INSERT INTO bansync_ignores (guild_id, user_id) VALUES ($1, $2)
ON CONFLICT DO NOTHING`, guildID, userID)
	return errors.WithMessage(err, "ignore user")
}

func UnignoreUser(ctx context.Context, guildID, userID int64) error {
	_, err := common.PQ.ExecContext(ctx, `DELETE FROM bansync_ignores WHERE guild_id = $1 AND user_id = $2`, guildID, userID)
	return errors.WithMessage(err, "unignore user")
}

func IsIgnored(ctx context.Context, guildID, userID int64) (bool, error) {
	var exists bool
	err := common.PQ.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM bansync_ignores WHERE guild_id = $1 AND user_id = $2)`,
		guildID, userID).Scan(&exists)
	return exists, err
}

func IgnoredUsers(ctx context.Context, guildID int64, limit int) ([]int64, error) {
	return queryIDs(ctx, `SELECT user_id FROM bansync_ignores WHERE guild_id = $1 ORDER BY created_at DESC LIMIT $2`, guildID, limit)
}

// ---- pending approvals ----

// addPending records an approval request. inserted is false when one for the
// same server, user and kind is already waiting.
func addPending(ctx context.Context, guildID, userID int64, kind string, listID int64) (inserted bool, err error) {
	res, err := common.PQ.ExecContext(ctx, `INSERT INTO bansync_pending (guild_id, user_id, kind, list_id)
VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, guildID, userID, kind, listID)
	if err != nil {
		return false, errors.WithMessage(err, "add pending approval")
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func setPendingMessage(ctx context.Context, guildID, userID int64, kind string, channelID, messageID int64) error {
	_, err := common.PQ.ExecContext(ctx, `UPDATE bansync_pending SET channel_id = $4, message_id = $5
WHERE guild_id = $1 AND user_id = $2 AND kind = $3`, guildID, userID, kind, channelID, messageID)
	return err
}

// takePending removes a waiting request and reports whether there was one, so
// two moderators clicking at once can't both act on it.
func takePending(ctx context.Context, guildID, userID int64, kind string) (bool, error) {
	res, err := common.PQ.ExecContext(ctx, `DELETE FROM bansync_pending WHERE guild_id = $1 AND user_id = $2 AND kind = $3`,
		guildID, userID, kind)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// takePendingMessage is takePending that also returns where its card was posted.
func takePendingMessage(ctx context.Context, guildID, userID int64, kind string) (channelID, messageID int64, ok bool) {
	err := common.PQ.QueryRowContext(ctx, `DELETE FROM bansync_pending WHERE guild_id = $1 AND user_id = $2 AND kind = $3
RETURNING channel_id, message_id`, guildID, userID, kind).Scan(&channelID, &messageID)
	return channelID, messageID, err == nil
}

func countPending(ctx context.Context, guildID int64) (int, error) {
	var n int
	err := common.PQ.QueryRowContext(ctx, `SELECT count(*) FROM bansync_pending WHERE guild_id = $1`, guildID).Scan(&n)
	return n, err
}

// ---- helpers ----

func queryIDs(ctx context.Context, query string, args ...any) ([]int64, error) {
	rows, err := common.PQ.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// GuildHandlers maps server IDs to the bot that handles them; servers without
// saved settings are Halo's.
func GuildHandlers(ctx context.Context, ids []int64) map[int64]string {
	handlers := make(map[int64]string, len(ids))
	if len(ids) == 0 {
		return handlers
	}

	rows, err := common.PQ.QueryContext(ctx, `SELECT guild_id, handler FROM bansync_guild_configs WHERE guild_id = ANY($1)`, pq.Array(ids))
	if err != nil {
		return handlers
	}
	defer rows.Close()

	for rows.Next() {
		var id int64
		var h string
		if rows.Scan(&id, &h) == nil {
			handlers[id] = h
		}
	}
	return handlers
}

// GuildNames maps server IDs to the names the bot last saw.
func GuildNames(ctx context.Context, ids []int64) map[int64]string {
	names := make(map[int64]string, len(ids))
	if len(ids) == 0 {
		return names
	}

	rows, err := common.PQ.QueryContext(ctx, `SELECT id, name FROM joined_guilds WHERE id = ANY($1)`, pq.Array(ids))
	if err != nil {
		return names
	}
	defer rows.Close()

	for rows.Next() {
		var id int64
		var name string
		if rows.Scan(&id, &name) == nil {
			names[id] = name
		}
	}
	return names
}

const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// newInviteCode makes a code like K7QM-2XRP-WD9A, avoiding look-alike characters.
func newInviteCode() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}

	var sb strings.Builder
	for i, v := range b {
		if i > 0 && i%4 == 0 {
			sb.WriteByte('-')
		}
		sb.WriteByte(codeAlphabet[int(v)%len(codeAlphabet)])
	}
	return sb.String()
}

func normalizeCode(code string) string {
	code = strings.ToUpper(strings.TrimSpace(code))
	code = strings.ReplaceAll(code, " ", "")
	if len(code) == 12 && !strings.Contains(code, "-") {
		code = code[0:4] + "-" + code[4:8] + "-" + code[8:12]
	}
	return code
}

func isUniqueViolation(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "23505"
}
