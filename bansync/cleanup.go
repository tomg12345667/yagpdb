package bansync

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"emperror.dev/errors"
	"github.com/botlabs-gg/yagpdb/v2/common"
	"github.com/botlabs-gg/yagpdb/v2/lib/discordgo"
	"github.com/botlabs-gg/yagpdb/v2/web"
	"github.com/lib/pq"
)

// Cleanup finds entries on a list that probably shouldn't be there. It only
// reports; the owner picks what to remove, and removing never unbans anyone.

const (
	burstMin          = 20               // this many bans...
	burstWindow       = 10 * time.Minute // ...this close together looks like a mass ban
	maxUserLookups    = 200              // per scan, for entries no ban list covers
	cleanupItemsShown = 50
)

// CleanupItem is one entry in the report.
type CleanupItem struct {
	UserID    int64
	Reason    string
	Source    string
	Moderator string
	CreatedAt time.Time
}

// Burst is a group of bans from one server (and moderator) in a short time.
type Burst struct {
	Source     string
	Moderator  string
	Start, End time.Time
	Items      CleanupItems
}

// CleanupReport is what the scan found.
type CleanupReport struct {
	ListID      int64
	Total       int
	Stale       CleanupItems // no longer banned in the server the ban came from
	Deleted     CleanupItems // the Discord account no longer exists
	LeftServers CleanupItems // from servers no longer on the list
	Bursts      []*Burst     // possible mass bans, to review
	Unchecked   int          // couldn't check whether still banned / account exists
	Notes       []string
}

func (r *CleanupReport) Empty() bool {
	return len(r.Stale) == 0 && len(r.Deleted) == 0 && len(r.LeftServers) == 0 && len(r.Bursts) == 0
}

// CleanupItems is a group of entries in the report.
type CleanupItems []CleanupItem

// IDs joins the user IDs for the review form.
func (items CleanupItems) IDs() string {
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = strconv.FormatInt(it.UserID, 10)
	}
	return strings.Join(parts, ",")
}

// Shown is the first few, for the page.
func (items CleanupItems) Shown() CleanupItems {
	if len(items) > cleanupItemsShown {
		return items[:cleanupItemsShown]
	}
	return items
}

// More is how many aren't shown.
func (items CleanupItems) More() int {
	if len(items) > cleanupItemsShown {
		return len(items) - cleanupItemsShown
	}
	return 0
}

// isDeletedUser: Discord keeps deleted accounts as "Deleted User" placeholders.
func isDeletedUser(u *discordgo.User) bool {
	if u == nil {
		return false
	}
	name := strings.ToLower(u.Username)
	return strings.HasPrefix(name, "deleted_user_") || strings.HasPrefix(name, "deleted user ") || name == "deleted user"
}

// Swapped out in tests.
var (
	cleanupFetchBans = func(guildID int64) ([]*discordgo.GuildBan, bool, error) { return fetchAllBans(guildID) }
	cleanupFetchUser = func(userID int64) (*discordgo.User, error) { return common.BotSession.User(userID) }
)

// ScanList builds a cleanup report for a list.
func ScanList(ctx context.Context, list *List) (*CleanupReport, error) {
	entries, err := ListEntries(ctx, list.ID, 1000000)
	if err != nil {
		return nil, err
	}
	guildIDs, err := ListGuilds(ctx, list.ID)
	if err != nil {
		return nil, err
	}
	members := map[int64]bool{}
	for _, id := range guildIDs {
		members[id] = true
	}
	nameIDs := append([]int64{}, guildIDs...)
	for _, e := range entries {
		if e.SourceGuildID != 0 {
			nameIDs = append(nameIDs, e.SourceGuildID)
		}
	}
	names := GuildNames(ctx, nameIDs)
	item := func(e *Entry) CleanupItem {
		src := "Owner"
		if e.SourceGuildID != 0 {
			src = names[e.SourceGuildID]
			if src == "" {
				src = fmt.Sprint(e.SourceGuildID)
			}
		}
		return CleanupItem{UserID: e.UserID, Reason: e.Reason, Source: src, Moderator: e.Moderator, CreatedAt: e.CreatedAt}
	}

	r := &CleanupReport{ListID: list.ID, Total: len(entries)}
	checkedUser := map[int64]bool{}

	// Bans from servers no longer on the list; the rest grouped by source.
	bySource := map[int64][]*Entry{}
	var lookups []*Entry
	for _, e := range entries {
		switch {
		case e.SourceGuildID != 0 && !members[e.SourceGuildID]:
			r.LeftServers = append(r.LeftServers, item(e))
			lookups = append(lookups, e)
		case e.SourceGuildID != 0:
			bySource[e.SourceGuildID] = append(bySource[e.SourceGuildID], e)
		default:
			lookups = append(lookups, e) // added by the owner
		}
	}

	// Still banned where the ban came from? One ban list download per server.
	sources := make([]int64, 0, len(bySource))
	for id := range bySource {
		sources = append(sources, id)
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i] < sources[j] })
	for _, src := range sources {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		bans, truncated, err := cleanupFetchBans(src)
		if err != nil {
			// Halo isn't in that server or can't see its bans (e.g. the Ban Sync bot handles it).
			r.Unchecked += len(bySource[src])
			lookups = append(lookups, bySource[src]...)
			continue
		}
		banned := make(map[int64]*discordgo.User, len(bans))
		for _, b := range bans {
			if b.User != nil {
				banned[b.User.ID] = b.User
			}
		}
		for _, e := range bySource[src] {
			u, ok := banned[e.UserID]
			switch {
			case !ok && truncated:
				lookups = append(lookups, e) // beyond what we downloaded; don't guess
			case !ok:
				r.Stale = append(r.Stale, item(e))
				lookups = append(lookups, e)
			case isDeletedUser(u):
				r.Deleted = append(r.Deleted, item(e))
				checkedUser[e.UserID] = true
			default:
				checkedUser[e.UserID] = true
			}
		}
		if truncated {
			r.Notes = append(r.Notes, fmt.Sprintf("%s has more bans than could be downloaded, so some of its entries weren't checked.", names[src]))
		}
	}

	// Look up the remaining accounts directly, up to a limit.
	looked := 0
	for _, e := range lookups {
		if checkedUser[e.UserID] {
			continue
		}
		if looked >= maxUserLookups {
			r.Notes = append(r.Notes, fmt.Sprintf("Only %d accounts were looked up this time. Run the cleanup again after removing these to check more.", maxUserLookups))
			break
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		looked++
		checkedUser[e.UserID] = true
		u, err := cleanupFetchUser(e.UserID)
		if err != nil {
			if common.IsDiscordErr(err, discordgo.ErrCodeUnknownUser) || isHTTPStatus(err, http.StatusNotFound) {
				r.Deleted = append(r.Deleted, item(e)) // not a real account (any more)
			}
			continue
		}
		if isDeletedUser(u) {
			r.Deleted = append(r.Deleted, item(e))
		}
	}

	r.Bursts = detectBursts(entries, item)
	return r, nil
}

func isHTTPStatus(err error, status int) bool {
	var rest *discordgo.RESTError
	return errors.As(err, &rest) && rest.Response != nil && rest.Response.StatusCode == status
}

// detectBursts finds runs of at least burstMin bans from the same server and
// moderator within burstWindow. Owner-added entries are left out.
func detectBursts(entries []*Entry, item func(*Entry) CleanupItem) []*Burst {
	type key struct {
		src int64
		mod string
	}
	groups := map[key][]*Entry{}
	for _, e := range entries {
		if e.SourceGuildID == 0 {
			continue
		}
		k := key{e.SourceGuildID, strings.ToLower(strings.TrimSpace(e.Moderator))}
		groups[k] = append(groups[k], e)
	}

	var out []*Burst
	for _, g := range groups {
		sort.Slice(g, func(i, j int) bool { return g[i].CreatedAt.Before(g[j].CreatedAt) })
		// Mark every ban inside some window of burstWindow holding burstMin or more.
		marked := make([]bool, len(g))
		j := 0
		for i := range g {
			if j < i {
				j = i
			}
			for j+1 < len(g) && g[j+1].CreatedAt.Sub(g[i].CreatedAt) <= burstWindow {
				j++
			}
			if j-i+1 >= burstMin {
				for k := i; k <= j; k++ {
					marked[k] = true
				}
			}
		}
		// Each run of marked bans is one burst.
		for i := 0; i < len(g); {
			if !marked[i] {
				i++
				continue
			}
			k := i
			for k+1 < len(g) && marked[k+1] {
				k++
			}
			b := &Burst{Start: g[i].CreatedAt, End: g[k].CreatedAt, Moderator: g[i].Moderator}
			for _, e := range g[i : k+1] {
				b.Items = append(b.Items, item(e))
			}
			b.Source = b.Items[0].Source
			out = append(out, b)
			i = k + 1
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start.After(out[j].Start) })
	return out
}

// RemoveEntries takes users off a list without unbanning anyone.
func RemoveEntries(ctx context.Context, listID int64, userIDs []int64) (int, error) {
	if len(userIDs) == 0 {
		return 0, nil
	}
	res, err := common.PQ.ExecContext(ctx, `DELETE FROM bansync_entries WHERE list_id = $1 AND user_id = ANY($2)`, listID, pq.Int64Array(userIDs))
	if err != nil {
		return 0, errors.WithMessage(err, "remove ban list entries")
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ---- owner panel ----

func handleOwnerCleanupScan(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	_, tmpl := web.GetBaseCPContextData(ctx)
	list, err := GetList(ctx, selectedListID(r))
	if err != nil || list == nil {
		return tmpl.AddAlerts(web.ErrorAlert("List not found.")), err
	}
	tmpl["SelectedListID"] = list.ID

	scanCtx, cancel := context.WithTimeout(ctx, 80*time.Second) // stay under Cloudflare's 100s limit
	defer cancel()
	report, err := ScanList(scanCtx, list)
	if err != nil {
		if scanCtx.Err() != nil {
			return tmpl.AddAlerts(web.ErrorAlert("The scan took too long. Try again in a minute.")), nil
		}
		return tmpl, err
	}
	tmpl["Cleanup"] = report
	if report.Empty() {
		tmpl.AddAlerts(web.SucessAlert(fmt.Sprintf("Checked %d bans: nothing to clean up.", report.Total)))
	}
	return tmpl, nil
}

func handleOwnerCleanupApply(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	_, tmpl := web.GetBaseCPContextData(ctx)
	list, err := GetList(ctx, selectedListID(r))
	if err != nil || list == nil {
		return tmpl.AddAlerts(web.ErrorAlert("List not found.")), err
	}
	tmpl["SelectedListID"] = list.ID
	if err := r.ParseForm(); err != nil {
		return tmpl, err
	}

	seen := map[int64]bool{}
	var ids []int64
	for _, group := range r.Form["remove"] {
		for _, s := range strings.Split(group, ",") {
			id, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
			if err == nil && id > 0 && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return tmpl.AddAlerts(web.WarningAlert("Nothing was ticked, so nothing was removed.")), nil
	}
	n, err := RemoveEntries(ctx, list.ID, ids)
	if err != nil {
		return tmpl, err
	}
	return tmpl.AddAlerts(web.SucessAlert(fmt.Sprintf("Removed %d bans from the list. Nobody was unbanned.", n))), nil
}
