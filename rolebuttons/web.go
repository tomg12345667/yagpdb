package rolebuttons

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/botlabs-gg/yagpdb/v2/common"
	"github.com/botlabs-gg/yagpdb/v2/common/cplogs"
	"github.com/botlabs-gg/yagpdb/v2/lib/discordgo"
	"github.com/botlabs-gg/yagpdb/v2/lib/dstate"
	"github.com/botlabs-gg/yagpdb/v2/web"
	"goji.io"
	"goji.io/pat"
)

//go:embed assets/rolebuttons.html
var pageHTML string

var (
	logSaved   = cplogs.RegisterActionFormat(&cplogs.ActionFormat{Key: "rolebuttons_saved", FormatString: "Saved role menu %d"})
	logDeleted = cplogs.RegisterActionFormat(&cplogs.ActionFormat{Key: "rolebuttons_deleted", FormatString: "Deleted role menu %d"})
)

func (p *Plugin) InitWeb() {
	web.AddHTMLTemplate("rolebuttons/assets/rolebuttons.html", pageHTML)
	web.AddSidebarItem(web.SidebarCategoryRoles, &web.SidebarItem{
		Name: "Role Menus",
		URL:  "rolemenus",
		Icon: "fas fa-hand-pointer",
	})

	sub := goji.SubMux()
	web.CPMux.Handle(pat.New("/rolemenus"), sub)
	web.CPMux.Handle(pat.New("/rolemenus/*"), sub)
	sub.Use(web.RequireBotMemberMW)

	get := web.ControllerHandler(handleGet, "cp_rolebuttons")
	sub.Handle(pat.Get(""), get)
	sub.Handle(pat.Get("/"), get)
	sub.Handle(pat.Post("/save"), web.ControllerPostHandler(handleSave, get, nil))
	sub.Handle(pat.Post("/repost"), web.ControllerPostHandler(handleRepost, get, nil))
	sub.Handle(pat.Post("/delete"), web.ControllerPostHandler(handleDelete, get, nil))
}

// What the editor's JavaScript gets.
type bootRole struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Color      string `json:"color"`
	Managed    bool   `json:"managed"`
	Assignable bool   `json:"assignable"`
}

type editorBoot struct {
	MenuID  string     `json:"menu_id"`
	Menu    *Menu      `json:"menu"`
	Roles   []bootRole `json:"roles"`
	MaxRows int        `json:"max_rows"`
}

// listedMenu is one row of the menu list.
type listedMenu struct {
	ID        int64
	Title     string
	ChannelID int64
	MessageID int64
	Roles     int
	Sections  int
}

func guildRoles(r *http.Request, g *dstate.GuildSet) (map[int64]RoleInfo, []bootRole) {
	highest, _ := r.Context().Value(common.ContextKeyHighestBotRole).(*discordgo.Role)
	roles := make([]discordgo.Role, 0, len(g.Roles))
	for _, role := range g.Roles {
		if role.ID != g.ID { // not @everyone
			roles = append(roles, role)
		}
	}
	sort.Slice(roles, func(i, j int) bool { return common.IsRoleAbove(&roles[i], &roles[j]) })

	info := make(map[int64]RoleInfo, len(roles))
	boot := make([]bootRole, 0, len(roles))
	for i := range roles {
		role := &roles[i]
		assignable := highest != nil && common.IsRoleAbove(highest, role)
		info[role.ID] = RoleInfo{Name: role.Name, Managed: role.Managed, Assignable: assignable}
		color := ""
		if role.Color != 0 {
			color = fmt.Sprintf("#%06x", role.Color)
		}
		boot = append(boot, bootRole{ID: strconv.FormatInt(role.ID, 10), Name: role.Name, Color: color,
			Managed: role.Managed, Assignable: assignable})
	}
	return info, boot
}

func formInt(r *http.Request, key string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(r.FormValue(key)), 10, 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func newMenuTemplate() *Menu {
	return &Menu{
		Title:       "Pick your roles",
		Description: "Click a button to add a role. Click it again to remove it.",
		Color:       DefaultColor,
		Sections:    []Section{{Name: "", Mode: ModeMulti, RequiredRoles: IDs{}, Options: []Option{}}},
	}
}

func handleGet(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	g, tmpl := web.GetBaseCPContextData(ctx)

	menus, err := GuildMenus(ctx, g.ID)
	if err != nil {
		return tmpl, err
	}
	listed := make([]listedMenu, 0, len(menus))
	for _, m := range menus {
		title := m.Title
		if title == "" {
			title = "Untitled menu"
		}
		listed = append(listed, listedMenu{ID: m.ID, Title: title, ChannelID: m.ChannelID, MessageID: m.MessageID,
			Roles: m.RoleCount(), Sections: len(m.Sections)})
	}
	tmpl["RoleMenus"] = listed
	tmpl["RoleMenuMax"] = MaxMenusPerGuild

	perms, _ := ctx.Value(common.ContextKeyBotPermissions).(int64)
	tmpl["RoleMenuNoManageRoles"] = perms&discordgo.PermissionManageRoles == 0

	// Which menu to show in the editor: the one just saved, a draft that
	// failed to save, ?edit=ID, or a new one with ?new=1.
	var editing *Menu
	var channel int64
	if draft, ok := tmpl["RoleMenuDraft"].(*Menu); ok {
		editing, channel = draft, draft.ChannelID
	} else {
		id, _ := tmpl["RoleMenuEditID"].(int64)
		if id == 0 {
			id = formInt(r, "edit")
		}
		if id != 0 {
			for _, m := range menus {
				if m.ID == id {
					editing, channel = m, m.ChannelID
				}
			}
		} else if r.FormValue("new") != "" && len(menus) < MaxMenusPerGuild {
			editing = newMenuTemplate()
		}
	}
	if editing == nil {
		return tmpl, nil
	}

	_, roles := guildRoles(r, g)
	menuID := ""
	if editing.ID != 0 {
		menuID = strconv.FormatInt(editing.ID, 10)
	}
	tmpl["RoleMenuEditing"] = true
	tmpl["RoleMenuEditingID"] = editing.ID
	tmpl["RoleMenuEditingPosted"] = editing.MessageID != 0
	tmpl["RoleMenuChannel"] = channel
	tmpl["RoleMenuBoot"] = editorBoot{MenuID: menuID, Menu: editing, Roles: roles, MaxRows: MaxRows}
	return tmpl, nil
}

func handleSave(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	g, tmpl := web.GetBaseCPContextData(ctx)

	submitted := &Menu{}
	if err := json.Unmarshal([]byte(r.FormValue("Data")), submitted); err != nil {
		return tmpl, web.NewPublicError("Couldn't read the menu. Reload the page and try again.")
	}
	submitted.GuildID = g.ID
	submitted.ChannelID = formInt(r, "Channel")

	id := formInt(r, "ID")
	var existing *Menu
	if id != 0 {
		var err error
		if existing, err = GetMenu(ctx, g.ID, id); err != nil {
			return tmpl, err
		}
		if existing == nil {
			return tmpl, web.NewPublicError("That menu was deleted.")
		}
		submitted.ID = existing.ID
		submitted.MessageID = existing.MessageID
		if submitted.NextOptionID < existing.NextOptionID {
			submitted.NextOptionID = existing.NextOptionID
		}
	} else {
		n, err := countMenus(ctx, g.ID)
		if err != nil {
			return tmpl, err
		}
		if n >= MaxMenusPerGuild {
			return tmpl, web.NewPublicError(fmt.Sprintf("You can have up to %d role menus.", MaxMenusPerGuild))
		}
	}

	fail := func(msg string) (web.TemplateData, error) {
		tmpl["RoleMenuDraft"] = submitted // keep their work on screen
		return tmpl, web.NewPublicError(msg)
	}

	if submitted.ChannelID == 0 || g.GetChannel(submitted.ChannelID) == nil {
		return fail("Pick a channel to post the menu in.")
	}
	roles, _ := guildRoles(r, g)
	submitted.Normalize()
	submitted.FillLabels(roles)
	if err := submitted.Validate(roles); err != nil {
		return fail(err.Error())
	}

	oldChannel := int64(0)
	if existing != nil {
		oldChannel = existing.ChannelID
	}
	if err := PostMenu(ctx, submitted, oldChannel); err != nil {
		if submitted.ID != 0 && existing == nil {
			// Created but couldn't post: keep it, and open it so they can fix the channel.
			tmpl["RoleMenuEditID"] = submitted.ID
			return tmpl, web.NewPublicError(err.Error() + " The menu was saved; fix that and press Save & post again.")
		}
		return fail(err.Error())
	}
	tmpl["RoleMenuEditID"] = submitted.ID
	go cplogs.RetryAddEntry(web.NewLogEntryFromContext(ctx, logSaved, &cplogs.Param{Type: cplogs.ParamTypeInt, Value: submitted.ID}))
	return tmpl, nil
}

func handleRepost(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	g, tmpl := web.GetBaseCPContextData(ctx)
	m, err := GetMenu(ctx, g.ID, formInt(r, "ID"))
	if err != nil || m == nil {
		return tmpl, err
	}
	// Post it fresh at the bottom of the channel.
	old := m.MessageID
	m.MessageID = 0
	if err := PostMenu(ctx, m, 0); err != nil {
		return tmpl, web.NewPublicError(err.Error())
	}
	if old != 0 {
		_ = common.BotSession.ChannelMessageDelete(m.ChannelID, old)
	}
	return tmpl, nil
}

func handleDelete(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	g, tmpl := web.GetBaseCPContextData(ctx)
	m, err := GetMenu(ctx, g.ID, formInt(r, "ID"))
	if err != nil || m == nil {
		return tmpl, err
	}
	if err := DeleteMenu(ctx, m); err != nil {
		return tmpl, err
	}
	go cplogs.RetryAddEntry(web.NewLogEntryFromContext(ctx, logDeleted, &cplogs.Param{Type: cplogs.ParamTypeInt, Value: m.ID}))
	return tmpl, nil
}
