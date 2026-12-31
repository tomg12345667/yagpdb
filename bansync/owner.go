package bansync

// Owner-panel pages for managing ban lists. The admin plugin mounts these
// under /admin, behind its bot-owner check.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/botlabs-gg/yagpdb/v2/web"
	"goji.io"
	"goji.io/pat"
)

const ownerEntriesShown = 100

// RegisterOwnerRoutes adds the ban list pages to the admin plugin's mux.
func RegisterOwnerRoutes(mux *goji.Mux) {
	get := web.ControllerHandler(handleOwnerGet, "bansync_owner")
	mux.Handle(pat.Get("/bansync"), get)
	mux.Handle(pat.Get("/bansync/"), get)
	mux.Handle(pat.Post("/bansync/create"), web.ControllerPostHandler(handleOwnerCreate, get, nil))
	mux.Handle(pat.Post("/bansync/update"), web.ControllerPostHandler(handleOwnerUpdate, get, nil))
	mux.Handle(pat.Post("/bansync/regencode"), web.ControllerPostHandler(handleOwnerRegenCode, get, nil))
	mux.Handle(pat.Post("/bansync/delete"), web.ControllerPostHandler(handleOwnerDelete, get, nil))
	mux.Handle(pat.Post("/bansync/removeserver"), web.ControllerPostHandler(handleOwnerRemoveServer, get, nil))
	mux.Handle(pat.Post("/bansync/addban"), web.ControllerPostHandler(handleOwnerAddBan, get, nil))
	mux.Handle(pat.Post("/bansync/removeban"), web.ControllerPostHandler(handleOwnerRemoveBan, get, nil))
	mux.Handle(pat.Post("/bansync/cleanup"), web.ControllerPostHandler(handleOwnerCleanupScan, get, nil))
	mux.Handle(pat.Post("/bansync/cleanup/apply"), web.ControllerPostHandler(handleOwnerCleanupApply, get, nil))
}

type OwnerServerRow struct {
	ID      int64
	Name    string
	ViaLite bool // handled by the Ban Sync bot rather than Halo
}

type OwnerEntryRow struct {
	UserID    int64
	Reason    string
	Source    string
	CreatedAt time.Time
}

func selectedListID(r *http.Request) int64 {
	if id := formID(r, "list_id"); id != 0 {
		return id
	}
	if id := formID(r, "list"); id != 0 {
		return id
	}
	return 0
}

func handleOwnerGet(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	_, tmpl := web.GetBaseCPContextData(ctx)

	lists, err := AllLists(ctx)
	if err != nil {
		return tmpl, err
	}
	tmpl["Lists"] = lists

	selected := selectedListID(r)
	if v, ok := tmpl["SelectedListID"].(int64); ok {
		selected = v // set by a POST handler, e.g. after creating a list
	}
	if selected == 0 {
		return tmpl, nil
	}

	list, err := GetList(ctx, selected)
	if err != nil {
		return tmpl, err
	}
	if list == nil {
		return tmpl, nil
	}
	tmpl["List"] = list

	guildIDs, err := ListGuilds(ctx, list.ID)
	if err != nil {
		return tmpl, err
	}

	entries, err := ListEntries(ctx, list.ID, ownerEntriesShown)
	if err != nil {
		return tmpl, err
	}

	nameIDs := append([]int64{}, guildIDs...)
	for _, e := range entries {
		if e.SourceGuildID != 0 {
			nameIDs = append(nameIDs, e.SourceGuildID)
		}
	}
	names := GuildNames(ctx, nameIDs)

	handlers := GuildHandlers(ctx, guildIDs)
	servers := make([]*OwnerServerRow, 0, len(guildIDs))
	for _, id := range guildIDs {
		servers = append(servers, &OwnerServerRow{ID: id, Name: names[id], ViaLite: handlers[id] == HandlerLite})
	}
	tmpl["Servers"] = servers

	rows := make([]*OwnerEntryRow, 0, len(entries))
	for _, e := range entries {
		source := "Owner"
		if e.SourceGuildID != 0 {
			source = names[e.SourceGuildID]
			if source == "" {
				source = fmt.Sprint(e.SourceGuildID)
			}
		}
		rows = append(rows, &OwnerEntryRow{UserID: e.UserID, Reason: e.Reason, Source: source, CreatedAt: e.CreatedAt})
	}
	tmpl["Entries"] = rows
	tmpl["EntriesShown"] = ownerEntriesShown

	return tmpl, nil
}

func listFormText(r *http.Request) (name, description string, problem string) {
	name = strings.TrimSpace(r.FormValue("name"))
	description = strings.TrimSpace(r.FormValue("description"))
	switch {
	case name == "":
		problem = "Give the list a name."
	case utf8.RuneCountInString(name) > 100:
		problem = "The name can be at most 100 characters."
	case utf8.RuneCountInString(description) > 500:
		problem = "The description can be at most 500 characters."
	}
	return
}

func handleOwnerCreate(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	_, tmpl := web.GetBaseCPContextData(ctx)

	name, description, problem := listFormText(r)
	if problem != "" {
		return tmpl.AddAlerts(web.ErrorAlert(problem)), nil
	}

	list, err := CreateList(ctx, name, description)
	if err != nil {
		return tmpl, err
	}
	tmpl["SelectedListID"] = list.ID
	return tmpl.AddAlerts(web.SucessAlert("Created " + list.Name + ". Share its invite code with the servers that should join.")), nil
}

func handleOwnerUpdate(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	_, tmpl := web.GetBaseCPContextData(ctx)

	name, description, problem := listFormText(r)
	if problem != "" {
		return tmpl.AddAlerts(web.ErrorAlert(problem)), nil
	}
	return tmpl, UpdateList(ctx, selectedListID(r), name, description)
}

func handleOwnerRegenCode(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	_, tmpl := web.GetBaseCPContextData(ctx)
	return tmpl, RegenerateCode(ctx, selectedListID(r))
}

func handleOwnerDelete(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	_, tmpl := web.GetBaseCPContextData(ctx)

	if err := DeleteList(ctx, selectedListID(r)); err != nil {
		return tmpl, err
	}
	tmpl["SelectedListID"] = int64(0)
	return tmpl.AddAlerts(web.SucessAlert("List deleted. Bans it already applied stay in place.")), nil
}

func handleOwnerRemoveServer(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	_, tmpl := web.GetBaseCPContextData(ctx)
	return tmpl, LeaveList(ctx, selectedListID(r), formID(r, "guild_id"))
}

func handleOwnerAddBan(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	_, tmpl := web.GetBaseCPContextData(ctx)

	list, err := GetList(ctx, selectedListID(r))
	if err != nil || list == nil {
		return tmpl.AddAlerts(web.ErrorAlert("List not found.")), err
	}

	userID := formID(r, "user_id")
	if userID == 0 {
		return tmpl.AddAlerts(web.ErrorAlert("Enter the user's Discord ID (a long number, not their username).")), nil
	}

	reason := strings.TrimSpace(r.FormValue("reason"))
	if reason == "" {
		reason = "Added by the list owner"
	}
	if utf8.RuneCountInString(reason) > 400 {
		return tmpl.AddAlerts(web.ErrorAlert("The reason can be at most 400 characters.")), nil
	}

	entry := &Entry{ListID: list.ID, UserID: userID, Reason: reason}
	inserted, err := AddEntry(ctx, entry)
	if err != nil {
		return tmpl, err
	}
	if !inserted {
		return tmpl.AddAlerts(web.WarningAlert("That user is already on this list.")), nil
	}

	go PropagateBan(backgroundCtx(), list, entry, 0)
	return tmpl.AddAlerts(web.SucessAlert("Added. Each server on the list applies it with its own settings.")), nil
}

func handleOwnerRemoveBan(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	_, tmpl := web.GetBaseCPContextData(ctx)

	list, err := GetList(ctx, selectedListID(r))
	if err != nil || list == nil {
		return tmpl.AddAlerts(web.ErrorAlert("List not found.")), err
	}

	userID := formID(r, "user_id")
	removed, err := RemoveEntry(ctx, list.ID, userID)
	if err != nil || !removed {
		return tmpl, err
	}

	if r.FormValue("unban") != "" {
		go PropagateUnban(backgroundCtx(), list, userID, 0, "Removed from the list by the list owner")
		return tmpl.AddAlerts(web.SucessAlert("Removed. Servers that banned them through this list are unbanning them, using their own settings.")), nil
	}
	return tmpl.AddAlerts(web.SucessAlert("Removed from the list. Existing bans were left in place.")), nil
}

// backgroundCtx outlives the web request, for work that keeps going after the page loads.
func backgroundCtx() context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	time.AfterFunc(15*time.Minute, cancel)
	return ctx
}
