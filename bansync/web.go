package bansync

import (
	_ "embed"
	"net/http"
	"strconv"
	"strings"

	"github.com/botlabs-gg/yagpdb/v2/common/cplogs"
	"github.com/botlabs-gg/yagpdb/v2/web"
	"goji.io"
	"goji.io/pat"
)

//go:embed assets/bansync.html
var pageHTML string

//go:embed assets/bansync_owner.html
var ownerPageHTML string

var panelLogKeyUpdated = cplogs.RegisterActionFormat(&cplogs.ActionFormat{Key: "bansync_settings_updated", FormatString: "Updated ban sync settings"})

const maxIgnoredShown = 100

func (p *Plugin) InitWeb() {
	web.AddHTMLTemplate("bansync/assets/bansync.html", pageHTML)
	web.AddHTMLTemplate("bansync/assets/bansync_owner.html", ownerPageHTML)

	web.AddSidebarItem(web.SidebarCategoryModeration, &web.SidebarItem{
		Name: "Ban Sync",
		URL:  "bansync",
		Icon: "fas fa-link",
	})

	sub := goji.SubMux()
	web.CPMux.Handle(pat.New("/bansync"), sub)
	web.CPMux.Handle(pat.New("/bansync/*"), sub)

	// No bot permission check: alert-only servers deliberately give the bot no moderator permissions.
	sub.Use(web.RequireBotMemberMW)

	get := web.ControllerHandler(handleGetDashboard, "cp_bansync")
	sub.Handle(pat.Get(""), get)
	sub.Handle(pat.Get("/"), get)
	sub.Handle(pat.Post(""), web.ControllerPostHandler(handleSaveSettings, get, nil))
	sub.Handle(pat.Post("/"), web.ControllerPostHandler(handleSaveSettings, get, nil))
	sub.Handle(pat.Post("/join"), web.ControllerPostHandler(handleJoin, get, nil))
	sub.Handle(pat.Post("/leave"), web.ControllerPostHandler(handleLeave, get, nil))
	sub.Handle(pat.Post("/sync"), web.ControllerPostHandler(handleSyncNow, get, nil))
	sub.Handle(pat.Post("/import"), web.ControllerPostHandler(handleImport, get, nil))
	sub.Handle(pat.Post("/unignore"), web.ControllerPostHandler(handleUnignore, get, nil))
}

func formID(r *http.Request, key string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(r.FormValue(key)), 10, 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func handleGetDashboard(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	g, tmpl := web.GetBaseCPContextData(ctx)

	cfg, err := GetGuildConfig(ctx, g.ID)
	if err != nil {
		return tmpl, err
	}
	lists, err := GuildLists(ctx, g.ID)
	if err != nil {
		return tmpl, err
	}
	ignored, err := IgnoredUsers(ctx, g.ID, maxIgnoredShown)
	if err != nil {
		return tmpl, err
	}
	pending, err := countPending(ctx, g.ID)
	if err != nil {
		return tmpl, err
	}

	tmpl["BanSync"] = cfg
	tmpl["BanSyncLists"] = lists
	tmpl["BanSyncIgnored"] = ignored
	tmpl["BanSyncPending"] = pending
	tmpl["ModeAuto"] = ModeAuto
	tmpl["ScopeAll"] = ScopeAll
	tmpl["HandlerLite"] = HandlerLite
	tmpl["ModeAlert"] = ModeAlert
	if cfg.HasStaffLink() {
		tmpl["BanSyncStaffGuild"] = guildName(cfg.StaffGuild)
	}
	return tmpl, nil
}

func handleSaveSettings(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	g, tmpl := web.GetBaseCPContextData(ctx)

	cfg, err := GetGuildConfig(ctx, g.ID)
	if err != nil {
		return tmpl, err
	}
	cfg.Mode = r.FormValue("Mode")
	cfg.Scope = r.FormValue("Scope")
	cfg.ApprovalChannel = formID(r, "ApprovalChannel")
	cfg.ShareBans = r.FormValue("ShareBans") != ""
	cfg.ShareUnbans = r.FormValue("ShareUnbans") != ""
	cfg.Handler = r.FormValue("Handler")

	if cfg.ApprovalChannel != 0 && g.GetChannel(cfg.ApprovalChannel) == nil {
		return tmpl.AddAlerts(web.ErrorAlert("That approval channel isn't in this server.")), nil
	}

	if err := r.ParseForm(); err != nil {
		return tmpl, err
	}
	roles := make([]int64, 0)
	for _, v := range r.Form["ApproverRoles"] {
		id, err := strconv.ParseInt(v, 10, 64)
		if err == nil && g.GetRole(id) != nil {
			roles = append(roles, id)
		}
	}
	cfg.ApproverRoles = roles

	if err := SaveGuildConfig(ctx, cfg); err != nil {
		return tmpl, err
	}

	if cfg.Mode == ModeApproval && cfg.ApprovalChannel == 0 {
		tmpl.AddAlerts(web.WarningAlert("Request approval needs an approval channel; list bans wait until you pick one."))
	}

	go cplogs.RetryAddEntry(web.NewLogEntryFromContext(ctx, panelLogKeyUpdated))
	return tmpl, nil
}

func handleJoin(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	g, tmpl := web.GetBaseCPContextData(ctx)

	code := strings.TrimSpace(r.FormValue("code"))
	if code == "" {
		return tmpl.AddAlerts(web.ErrorAlert("Enter an invite code.")), nil
	}

	list, err := ListByCode(ctx, code)
	if err != nil {
		return tmpl, err
	}
	if list == nil {
		return tmpl.AddAlerts(web.ErrorAlert("That invite code doesn't match any ban list.")), nil
	}

	joined, err := JoinList(ctx, list.ID, g.ID)
	if err != nil {
		return tmpl, err
	}
	if !joined {
		return tmpl.AddAlerts(web.WarningAlert("This server is already on " + list.Name + ".")), nil
	}

	cfg, err := GetGuildConfig(ctx, g.ID)
	if err != nil {
		return tmpl, err
	}
	RunFullSyncAndReport(g.ID, cfg.ApprovalChannel)

	return tmpl.AddAlerts(web.SucessAlert("Joined " + list.Name + ". Its bans are being applied now, using your settings.")), nil
}

func handleLeave(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	g, tmpl := web.GetBaseCPContextData(ctx)

	if err := LeaveList(ctx, formID(r, "list_id"), g.ID); err != nil {
		return tmpl, err
	}
	return tmpl, nil
}

func handleSyncNow(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	g, tmpl := web.GetBaseCPContextData(ctx)

	cfg, err := GetGuildConfig(ctx, g.ID)
	if err != nil {
		return tmpl, err
	}

	RunFullSyncAndReport(g.ID, cfg.ApprovalChannel)
	msg := "Sync started."
	if cfg.ApprovalChannel != 0 {
		msg += " The result will be posted in your approval channel."
	}
	return tmpl.AddAlerts(web.SucessAlert(msg)), nil
}

func handleImport(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	g, tmpl := web.GetBaseCPContextData(ctx)

	cfg, err := GetGuildConfig(ctx, g.ID)
	if err != nil {
		return tmpl, err
	}
	if !cfg.ShareBans {
		return tmpl.AddAlerts(web.ErrorAlert("Turn on sharing this server's bans first.")), nil
	}

	RunImportAndReport(g.ID, cfg.ApprovalChannel)
	msg := "Import started."
	if cfg.ApprovalChannel != 0 {
		msg += " The result will be posted in your approval channel."
	}
	return tmpl.AddAlerts(web.SucessAlert(msg)), nil
}

func handleUnignore(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	g, tmpl := web.GetBaseCPContextData(ctx)

	if err := UnignoreUser(ctx, g.ID, formID(r, "user_id")); err != nil {
		return tmpl, err
	}
	return tmpl, nil
}
