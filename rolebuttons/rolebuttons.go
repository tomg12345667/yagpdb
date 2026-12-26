// Package rolebuttons is Halo's role menu system: a message with buttons
// that members click to add or remove roles. Menus are built on the
// dashboard, and each menu has one or more sections (Colors, Pings, ...),
// each with its own rules: pick one, a maximum, required roles, and roles
// that are removed again after a set time.
package rolebuttons

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"emperror.dev/errors"
	"github.com/botlabs-gg/yagpdb/v2/common"
	"github.com/botlabs-gg/yagpdb/v2/lib/discordgo"
)

var logger = common.GetPluginLogger(&Plugin{})

type Plugin struct{}

func (p *Plugin) PluginInfo() *common.PluginInfo {
	return &common.PluginInfo{
		Name:     "Role Menus",
		SysName:  "rolebuttons",
		Category: common.PluginCategoryMisc,
	}
}

func RegisterPlugin() {
	common.InitSchemas("rolebuttons", DBSchemas...)
	common.RegisterPlugin(&Plugin{})
}

var DBSchemas = []string{`
CREATE TABLE IF NOT EXISTS rolebuttons_menus (
	id BIGSERIAL PRIMARY KEY,
	guild_id BIGINT NOT NULL,
	channel_id BIGINT NOT NULL,
	message_id BIGINT NOT NULL DEFAULT 0,
	data JSONB NOT NULL,
	created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now(),
	updated_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now()
);
`, `
CREATE INDEX IF NOT EXISTS rolebuttons_menus_guild_idx ON rolebuttons_menus(guild_id);
`}

// Limits. Discord allows 5 rows of 5 buttons per message, and every section
// starts on a new row.
const (
	MaxMenusPerGuild   = 50
	MaxRows            = 5
	MaxButtonsPerRow   = 5
	MaxTitleLen        = 256
	MaxDescriptionLen  = 2000
	MaxSectionNameLen  = 100
	MaxSectionNoteLen  = 300
	MaxLabelLen        = 80
	MaxTempMinutes     = 365 * 24 * 60
	MaxRequiredRoles   = 10
	DefaultColor       = 0x5865F2
	customIDPrefix     = "rb:"
	ModeMulti          = "multi"
	ModeSingle         = "single"
	StylePrimary       = "primary"
	StyleSecondary     = "secondary"
	StyleSuccess       = "success"
	StyleDanger        = "danger"
	defaultButtonStyle = StyleSecondary
)

// IDs are strings in JSON, because the dashboard's JavaScript can't hold
// Discord IDs as numbers without losing digits.
type IDs []int64

func (l IDs) MarshalJSON() ([]byte, error) {
	out := make([]string, len(l))
	for i, v := range l {
		out[i] = strconv.FormatInt(v, 10)
	}
	return json.Marshal(out)
}

func (l *IDs) UnmarshalJSON(b []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := make(IDs, 0, len(raw))
	for _, r := range raw {
		s := strings.Trim(string(r), `"`)
		if s == "" {
			continue
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return fmt.Errorf("bad id %q", s)
		}
		out = append(out, v)
	}
	*l = out
	return nil
}

// Menu is one role menu message.
type Menu struct {
	ID        int64 `json:"-"`
	GuildID   int64 `json:"-"`
	ChannelID int64 `json:"-"`
	MessageID int64 `json:"-"`

	Title       string    `json:"title"`
	Description string    `json:"description"`
	Color       int       `json:"color"`
	Sections    []Section `json:"sections"`
	// NextOptionID gives every button a stable ID, so editing a menu
	// doesn't break buttons on the posted message.
	NextOptionID int `json:"next_option_id"`
}

// Section is a group of buttons with its own rules.
type Section struct {
	Name          string   `json:"name"`
	Note          string   `json:"note"`
	Mode          string   `json:"mode"`           // multi or single (pick one)
	Max           int      `json:"max"`            // multi: most roles from this section, 0 = no limit
	RequiredRoles IDs      `json:"required_roles"` // must have one of these to use the section
	TempMinutes   int      `json:"temp_minutes"`   // roles are removed after this long, 0 = keep
	Options       []Option `json:"options"`
}

// Option is one button.
type Option struct {
	ID     int    `json:"id"`
	RoleID int64  `json:"role_id,string"`
	Label  string `json:"label"`
	Emoji  string `json:"emoji"`
	Style  string `json:"style"`
}

// ---- storage ----

func scanMenu(row interface{ Scan(...any) error }) (*Menu, error) {
	m := &Menu{}
	var data []byte
	if err := row.Scan(&m.ID, &m.GuildID, &m.ChannelID, &m.MessageID, &data); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, m); err != nil {
		return nil, errors.WithMessage(err, "decode role menu")
	}
	return m, nil
}

const menuCols = `id, guild_id, channel_id, message_id, data`

// GetMenu loads one of a server's menus, or nil.
func GetMenu(ctx context.Context, guildID, id int64) (*Menu, error) {
	m, err := scanMenu(common.PQ.QueryRowContext(ctx, `SELECT `+menuCols+` FROM rolebuttons_menus WHERE id = $1 AND guild_id = $2`, id, guildID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return m, errors.WithMessage(err, "load role menu")
}

// GuildMenus lists a server's menus, oldest first.
func GuildMenus(ctx context.Context, guildID int64) ([]*Menu, error) {
	rows, err := common.PQ.QueryContext(ctx, `SELECT `+menuCols+` FROM rolebuttons_menus WHERE guild_id = $1 ORDER BY id`, guildID)
	if err != nil {
		return nil, errors.WithMessage(err, "list role menus")
	}
	defer rows.Close()
	var out []*Menu
	for rows.Next() {
		m, err := scanMenu(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func countMenus(ctx context.Context, guildID int64) (int, error) {
	var n int
	err := common.PQ.QueryRowContext(ctx, `SELECT count(*) FROM rolebuttons_menus WHERE guild_id = $1`, guildID).Scan(&n)
	return n, err
}

// SaveMenu inserts a new menu (ID 0) or updates an existing one.
func SaveMenu(ctx context.Context, m *Menu) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if m.ID == 0 {
		err = common.PQ.QueryRowContext(ctx, `INSERT INTO rolebuttons_menus (guild_id, channel_id, message_id, data)
VALUES ($1, $2, $3, $4) RETURNING id`, m.GuildID, m.ChannelID, m.MessageID, data).Scan(&m.ID)
		return errors.WithMessage(err, "create role menu")
	}
	_, err = common.PQ.ExecContext(ctx, `UPDATE rolebuttons_menus SET channel_id = $3, message_id = $4, data = $5, updated_at = now()
WHERE id = $1 AND guild_id = $2`, m.ID, m.GuildID, m.ChannelID, m.MessageID, data)
	return errors.WithMessage(err, "save role menu")
}

func deleteMenu(ctx context.Context, guildID, id int64) error {
	_, err := common.PQ.ExecContext(ctx, `DELETE FROM rolebuttons_menus WHERE id = $1 AND guild_id = $2`, id, guildID)
	return errors.WithMessage(err, "delete role menu")
}

// ---- validation ----

// RoleInfo is what validation needs to know about a server's roles.
type RoleInfo struct {
	Name       string
	Managed    bool // bot and booster roles can't be given out
	Assignable bool // below Halo's highest role
}

// Normalize fills defaults, trims text, and gives new buttons IDs.
func (m *Menu) Normalize() {
	m.Title = strings.TrimSpace(m.Title)
	m.Description = strings.TrimSpace(m.Description)
	if m.Color <= 0 || m.Color > 0xFFFFFF {
		m.Color = DefaultColor
	}
	used := map[int]bool{}
	maxID := 0
	for _, s := range m.Sections {
		for _, o := range s.Options {
			if o.ID > maxID {
				maxID = o.ID
			}
		}
	}
	if m.NextOptionID <= maxID {
		m.NextOptionID = maxID + 1
	}
	for i := range m.Sections {
		s := &m.Sections[i]
		s.Name = strings.TrimSpace(s.Name)
		s.Note = strings.TrimSpace(s.Note)
		if s.Mode != ModeSingle {
			s.Mode = ModeMulti
		}
		if s.Mode == ModeSingle || s.Max < 0 {
			s.Max = 0
		}
		if s.TempMinutes < 0 {
			s.TempMinutes = 0
		}
		if s.RequiredRoles == nil {
			s.RequiredRoles = IDs{}
		}
		for j := range s.Options {
			o := &s.Options[j]
			o.Label = strings.TrimSpace(o.Label)
			o.Emoji = strings.TrimSpace(o.Emoji)
			switch o.Style {
			case StylePrimary, StyleSecondary, StyleSuccess, StyleDanger:
			default:
				o.Style = defaultButtonStyle
			}
			if o.ID <= 0 || used[o.ID] {
				o.ID = m.NextOptionID
				m.NextOptionID++
			}
			used[o.ID] = true
		}
	}
}

// FillLabels gives buttons without a label their role's name.
func (m *Menu) FillLabels(roles map[int64]RoleInfo) {
	for i := range m.Sections {
		for j := range m.Sections[i].Options {
			o := &m.Sections[i].Options[j]
			if o.Label == "" {
				if info, ok := roles[o.RoleID]; ok {
					o.Label = info.Name
					if utf8.RuneCountInString(o.Label) > MaxLabelLen {
						o.Label = string([]rune(o.Label)[:MaxLabelLen])
					}
				}
			}
		}
	}
}

// Validate checks the menu against Discord's limits and the server's roles.
// roles maps the server's role IDs; it's skipped when nil.
func (m *Menu) Validate(roles map[int64]RoleInfo) error {
	if m.Title == "" && m.Description == "" {
		return errors.New("Give the menu a title or some text.")
	}
	if utf8.RuneCountInString(m.Title) > MaxTitleLen {
		return fmt.Errorf("The title can be at most %d characters.", MaxTitleLen)
	}
	if utf8.RuneCountInString(m.Description) > MaxDescriptionLen {
		return fmt.Errorf("The text can be at most %d characters.", MaxDescriptionLen)
	}
	if len(m.Sections) == 0 {
		return errors.New("Add at least one section with a role in it.")
	}
	rows := 0
	seen := map[int64]string{}
	for i, s := range m.Sections {
		name := s.Name
		if name == "" {
			name = fmt.Sprintf("Section %d", i+1)
		}
		if utf8.RuneCountInString(s.Name) > MaxSectionNameLen {
			return fmt.Errorf("%s: the name can be at most %d characters.", name, MaxSectionNameLen)
		}
		if utf8.RuneCountInString(s.Note) > MaxSectionNoteLen {
			return fmt.Errorf("%s: the note can be at most %d characters.", name, MaxSectionNoteLen)
		}
		if len(s.Options) == 0 {
			return fmt.Errorf("%s has no roles. Add one or remove the section.", name)
		}
		if s.Max > len(s.Options) {
			return fmt.Errorf("%s: the maximum (%d) is more than the number of roles in it.", name, s.Max)
		}
		if s.TempMinutes > MaxTempMinutes {
			return fmt.Errorf("%s: temporary roles can last at most 365 days.", name)
		}
		if len(s.RequiredRoles) > MaxRequiredRoles {
			return fmt.Errorf("%s: at most %d required roles.", name, MaxRequiredRoles)
		}
		for _, r := range s.RequiredRoles {
			if roles != nil {
				if _, ok := roles[r]; !ok {
					return fmt.Errorf("%s: a required role no longer exists. Pick it again.", name)
				}
			}
		}
		rows += (len(s.Options) + MaxButtonsPerRow - 1) / MaxButtonsPerRow
		for _, o := range s.Options {
			if o.RoleID == 0 {
				return fmt.Errorf("%s: pick a role for every button.", name)
			}
			label := o.Label
			if roles != nil {
				info, ok := roles[o.RoleID]
				if !ok {
					return fmt.Errorf("%s: a role no longer exists. Pick it again.", name)
				}
				if label == "" {
					label = info.Name
				}
				if info.Managed {
					return fmt.Errorf("%s: %s is managed by Discord or another bot and can't be given out.", name, info.Name)
				}
				if !info.Assignable {
					return fmt.Errorf("%s: %s is above Halo's highest role. Move Halo's role above it in Server Settings → Roles.", name, info.Name)
				}
			}
			if o.Label == "" {
				return fmt.Errorf("%s: every button needs a label.", name)
			}
			if utf8.RuneCountInString(o.Label) > MaxLabelLen {
				return fmt.Errorf("%s: button labels can be at most %d characters.", name, MaxLabelLen)
			}
			if o.Emoji != "" && parseEmoji(o.Emoji) == nil {
				return fmt.Errorf("%s: %q isn't an emoji. Use an emoji like 🔴, or a server emoji like <:name:123>.", label, o.Emoji)
			}
			if prev, ok := seen[o.RoleID]; ok {
				return fmt.Errorf("A role is on two buttons (%s and %s). Each role can only be on one button per menu.", prev, label)
			}
			seen[o.RoleID] = label
		}
	}
	if rows > MaxRows {
		return fmt.Errorf("Too many buttons: this menu needs %d rows, and Discord allows %d. Each section starts a new row of up to 5 buttons.", rows, MaxRows)
	}
	return nil
}

// RowsUsed is how many of Discord's 5 button rows the menu takes.
func (m *Menu) RowsUsed() int {
	rows := 0
	for _, s := range m.Sections {
		rows += (len(s.Options) + MaxButtonsPerRow - 1) / MaxButtonsPerRow
	}
	return rows
}

// RoleCount is the number of buttons in the menu.
func (m *Menu) RoleCount() int {
	n := 0
	for _, s := range m.Sections {
		n += len(s.Options)
	}
	return n
}

func (m *Menu) findOption(id int) (*Section, *Option) {
	for i := range m.Sections {
		for j := range m.Sections[i].Options {
			if m.Sections[i].Options[j].ID == id {
				return &m.Sections[i], &m.Sections[i].Options[j]
			}
		}
	}
	return nil, nil
}

// ---- the message ----

var customEmojiRe = regexp.MustCompile(`^<(a?):([A-Za-z0-9_~]{1,32}):(\d{15,21})>$`)

// parseEmoji accepts a unicode emoji or a custom one like <:name:id>.
func parseEmoji(s string) *discordgo.ComponentEmoji {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if m := customEmojiRe.FindStringSubmatch(s); m != nil {
		id, err := strconv.ParseInt(m[3], 10, 64)
		if err != nil {
			return nil
		}
		return &discordgo.ComponentEmoji{ID: id, Name: m[2], Animated: m[1] == "a"}
	}
	// A unicode emoji: short, no letters, digits or spaces on their own.
	if utf8.RuneCountInString(s) > 10 || strings.ContainsAny(s, " <>:") {
		return nil
	}
	for _, r := range s {
		if r < 0x80 && r != '#' && r != '*' && (r < '0' || r > '9') {
			return nil
		}
		if r >= 0x80 && r < 0x2000 && r != 0xA9 && r != 0xAE {
			return nil // letters from other scripts, not emoji
		}
	}
	return &discordgo.ComponentEmoji{Name: s}
}

func customID(menuID int64, optionID int) string {
	return fmt.Sprintf("%s%d:%d", customIDPrefix, menuID, optionID)
}

func parseCustomID(id string) (menuID int64, optionID int, ok bool) {
	if !strings.HasPrefix(id, customIDPrefix) {
		return 0, 0, false
	}
	parts := strings.Split(strings.TrimPrefix(id, customIDPrefix), ":")
	if len(parts) != 2 {
		return 0, 0, false
	}
	menuID, err1 := strconv.ParseInt(parts[0], 10, 64)
	opt, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || menuID <= 0 || opt <= 0 {
		return 0, 0, false
	}
	return menuID, opt, true
}

func buttonStyle(s string) discordgo.ButtonStyle {
	switch s {
	case StylePrimary:
		return discordgo.PrimaryButton
	case StyleSuccess:
		return discordgo.SuccessButton
	case StyleDanger:
		return discordgo.DangerButton
	}
	return discordgo.SecondaryButton
}

// HumanMinutes turns minutes into "1 day", "3 hours", "1 day 6 hours".
func HumanMinutes(min int) string {
	if min <= 0 {
		return ""
	}
	d, h, m := min/1440, (min%1440)/60, min%60
	var parts []string
	unit := func(n int, s string) {
		if n == 1 {
			parts = append(parts, "1 "+s)
		} else if n > 1 {
			parts = append(parts, fmt.Sprintf("%d %ss", n, s))
		}
	}
	unit(d, "day")
	unit(h, "hour")
	unit(m, "minute")
	return strings.Join(parts, " ")
}

// Rules describes a section's rules in one line, for the menu message.
func (s *Section) Rules() string {
	var parts []string
	switch {
	case s.Mode == ModeSingle:
		parts = append(parts, "Pick one")
	case s.Max == 1:
		parts = append(parts, "Pick up to 1")
	case s.Max > 1:
		parts = append(parts, fmt.Sprintf("Pick up to %d", s.Max))
	default:
		parts = append(parts, "Pick as many as you like")
	}
	if len(s.RequiredRoles) > 0 {
		mentions := make([]string, len(s.RequiredRoles))
		for i, r := range s.RequiredRoles {
			mentions[i] = fmt.Sprintf("<@&%d>", r)
		}
		parts = append(parts, "needs "+strings.Join(mentions, " or "))
	}
	if s.TempMinutes > 0 {
		parts = append(parts, "removed after "+HumanMinutes(s.TempMinutes))
	}
	return strings.Join(parts, " · ")
}

// BuildMessage is the menu's embed and buttons.
func (m *Menu) BuildMessage() (*discordgo.MessageEmbed, []discordgo.TopLevelComponent) {
	embed := &discordgo.MessageEmbed{
		Title:       m.Title,
		Description: m.Description,
		Color:       m.Color,
		Footer:      &discordgo.MessageEmbedFooter{Text: "Click a button to add or remove a role."},
	}
	var rows []discordgo.TopLevelComponent
	for i := range m.Sections {
		s := &m.Sections[i]
		value := s.Rules()
		if s.Note != "" {
			value = s.Note + "\n-# " + value
		}
		name := s.Name
		if name == "" {
			if len(m.Sections) == 1 {
				name = "\u200b"
			} else {
				name = fmt.Sprintf("Section %d", i+1)
			}
		}
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: name, Value: value})

		var row discordgo.ActionsRow
		for _, o := range s.Options {
			b := discordgo.Button{Label: o.Label, Style: buttonStyle(o.Style), CustomID: customID(m.ID, o.ID)}
			if e := parseEmoji(o.Emoji); e != nil {
				b.Emoji = e
			}
			if b.Label == "" {
				b.Label = "Role" // Discord rejects empty labels; Validate normally prevents this
			}
			row.Components = append(row.Components, b)
			if len(row.Components) == MaxButtonsPerRow {
				rows = append(rows, row)
				row = discordgo.ActionsRow{}
			}
		}
		if len(row.Components) > 0 {
			rows = append(rows, row)
		}
	}
	return embed, rows
}

// ---- clicking a button ----

// Outcome is what a click does.
type Outcome struct {
	Add     int64   // role to add, 0 for none
	Remove  []int64 // roles to remove
	Message string  // what the member is told
	Temp    time.Duration
}

func hasRole(roles []int64, id int64) bool {
	for _, r := range roles {
		if r == id {
			return true
		}
	}
	return false
}

// Decide works out what clicking opt (in section s) does for a member with
// memberRoles. A non-empty refusal means nothing happens.
func Decide(memberRoles []int64, s *Section, opt *Option) (out Outcome, refusal string) {
	role := fmt.Sprintf("<@&%d>", opt.RoleID)

	if hasRole(memberRoles, opt.RoleID) {
		return Outcome{Remove: []int64{opt.RoleID}, Message: "Removed " + role + "."}, ""
	}

	if len(s.RequiredRoles) > 0 {
		ok := false
		for _, r := range s.RequiredRoles {
			if hasRole(memberRoles, r) {
				ok = true
				break
			}
		}
		if !ok {
			mentions := make([]string, len(s.RequiredRoles))
			for i, r := range s.RequiredRoles {
				mentions[i] = fmt.Sprintf("<@&%d>", r)
			}
			return Outcome{}, "You need " + strings.Join(mentions, " or ") + " to pick from " + sectionLabel(s) + "."
		}
	}

	out.Add = opt.RoleID
	var have []int64
	for _, o := range s.Options {
		if o.RoleID != opt.RoleID && hasRole(memberRoles, o.RoleID) {
			have = append(have, o.RoleID)
		}
	}
	switch {
	case s.Mode == ModeSingle:
		out.Remove = have
	case s.Max > 0 && len(have) >= s.Max:
		return Outcome{}, fmt.Sprintf("You can have up to %d from %s. Click one you have to remove it first.", s.Max, sectionLabel(s))
	}

	out.Message = "Added " + role
	if s.TempMinutes > 0 {
		out.Temp = time.Duration(s.TempMinutes) * time.Minute
		out.Message += " for " + HumanMinutes(s.TempMinutes)
	}
	if len(out.Remove) > 0 {
		removed := make([]string, len(out.Remove))
		for i, r := range out.Remove {
			removed[i] = fmt.Sprintf("<@&%d>", r)
		}
		out.Message += " and removed " + strings.Join(removed, ", ")
	}
	out.Message += "."
	return out, ""
}

func sectionLabel(s *Section) string {
	if s.Name != "" {
		return "**" + s.Name + "**"
	}
	return "this menu"
}
