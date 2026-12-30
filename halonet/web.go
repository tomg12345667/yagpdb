package halonet

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/botlabs-gg/yagpdb/v2/common"
	"github.com/botlabs-gg/yagpdb/v2/common/cplogs"
	"github.com/botlabs-gg/yagpdb/v2/web"
	"github.com/lib/pq"
	"goji.io"
	"goji.io/pat"
	"golang.org/x/time/rate"
)

var (
	//go:embed assets/halonet.html
	pageHTML string
	//go:embed assets/halonet_owner.html
	ownerPageHTML string
)

var logSettings = cplogs.RegisterActionFormat(&cplogs.ActionFormat{Key: "halonet_settings", FormatString: "Updated Halo Network settings"})

func (p *Plugin) InitWeb() {
	web.AddHTMLTemplate("halonet/assets/halonet.html", pageHTML)
	web.AddHTMLTemplate("halonet/assets/halonet_owner.html", ownerPageHTML)
	if IsPeer() {
		return // a peer reports to the hub; the hub's pages and API aren't used here
	}
	web.AddSidebarItem(web.SidebarCategoryModeration, &web.SidebarItem{
		Name: "Halo Network",
		URL:  "halonet",
		Icon: "fas fa-network-wired",
	})

	sub := goji.SubMux()
	web.CPMux.Handle(pat.New("/halonet"), sub)
	web.CPMux.Handle(pat.New("/halonet/*"), sub)
	sub.Use(web.RequireBotMemberMW)
	get := web.ControllerHandler(handleGuildGet, "cp_halonet")
	sub.Handle(pat.Get(""), get)
	sub.Handle(pat.Get("/"), get)
	sub.Handle(pat.Post(""), web.ControllerPostHandler(handleGuildSave, get, nil))
	sub.Handle(pat.Post("/"), web.ControllerPostHandler(handleGuildSave, get, nil))

	// The API peers report to.
	web.RootMux.Handle(pat.Post("/halonet/api/heartbeat"), apiHandler(apiHeartbeat))
	web.RootMux.Handle(pat.Post("/halonet/api/event"), apiHandler(apiEvent))
}

// ---- API ----

var (
	limitersMu sync.Mutex
	limiters   = map[int64]*rate.Limiter{}
)

// Each peer may make 10 requests a second, with bursts of 60.
func allow(peerID int64) bool {
	limitersMu.Lock()
	defer limitersMu.Unlock()
	l, ok := limiters[peerID]
	if !ok {
		l = rate.NewLimiter(10, 60)
		limiters[peerID] = l
	}
	return l.Allow()
}

func apiReply(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	body := map[string]any{"ok": status < 300}
	if msg != "" {
		body["error"] = msg
	}
	json.NewEncoder(w).Encode(body)
}

func apiHandler(inner func(w http.ResponseWriter, r *http.Request, p *Peer)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		p, err := PeerByKey(r.Context(), key)
		if err != nil {
			logger.WithError(err).Error("Halo Network: checking key")
			apiReply(w, http.StatusInternalServerError, "server error")
			return
		}
		if p == nil {
			apiReply(w, http.StatusUnauthorized, "unknown or disabled key")
			return
		}
		if !allow(p.ID) {
			apiReply(w, http.StatusTooManyRequests, "slow down")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		inner(w, r, p)
	})
}

func apiHeartbeat(w http.ResponseWriter, r *http.Request, p *Peer) {
	var body HeartbeatBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apiReply(w, http.StatusBadRequest, "bad JSON")
		return
	}
	ids := make([]int64, 0, len(body.Guilds))
	names := make(map[string]string, len(body.Guilds))
	for _, g := range body.Guilds {
		if g.ID > 0 {
			ids = append(ids, g.ID)
			names[strconv.FormatInt(g.ID, 10)] = g.Name
		}
	}
	if err := Heartbeat(r.Context(), p.ID, ids, names, body.Version); err != nil {
		logger.WithError(err).Error("Halo Network: heartbeat")
		apiReply(w, http.StatusInternalServerError, "server error")
		return
	}
	apiReply(w, http.StatusOK, "")
}

func apiEvent(w http.ResponseWriter, r *http.Request, p *Peer) {
	var e Event
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
		apiReply(w, http.StatusBadRequest, "bad JSON")
		return
	}
	if err := e.Clean(); err != nil {
		apiReply(w, http.StatusBadRequest, err.Error())
		return
	}
	// A peer can only report servers it says it's in.
	known := false
	for _, g := range p.Guilds {
		if g == e.GuildID {
			known = true
			break
		}
	}
	if !known {
		apiReply(w, http.StatusForbidden, "that server isn't in this instance's last heartbeat")
		return
	}
	if e.GuildName == "" {
		e.GuildName = p.GuildName(e.GuildID)
	}
	e.Source = p.Name
	if err := Publish(r.Context(), &e); err != nil {
		logger.WithError(err).Error("Halo Network: saving event")
		apiReply(w, http.StatusInternalServerError, "server error")
		return
	}
	apiReply(w, http.StatusOK, "")
}

// ---- server page ----

func formID(r *http.Request, key string) int64 {
	v, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue(key)), 10, 64)
	if v < 0 {
		return 0
	}
	return v
}

// KindOption is a feed checkbox.
type KindOption struct {
	Kind, Label string
	On          bool
}

func handleGuildGet(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	g, tmpl := web.GetBaseCPContextData(ctx)
	gs, err := GetGuildSettings(ctx, g.ID)
	if err != nil {
		return tmpl, err
	}
	tmpl["HaloNet"] = gs
	kinds := make([]KindOption, 0, len(AllKinds))
	for _, k := range AllKinds {
		kinds = append(kinds, KindOption{Kind: k, Label: KindLabel(k), On: gs.Shows(k)})
	}
	tmpl["HaloNetKinds"] = kinds
	cov, err := CoverageFor(ctx, g.ID)
	if err != nil {
		return tmpl, err
	}
	tmpl["HaloNetCoverage"] = cov
	events, err := RecentEvents(ctx, 0, 15)
	if err != nil {
		return tmpl, err
	}
	tmpl["HaloNetEvents"] = events
	tmpl["HaloNetName"] = selfNameWeb()
	return tmpl, nil
}

// selfNameWeb is the bot's name for the dashboard.
func selfNameWeb() string {
	if common.BotUser != nil && common.BotUser.Username != "" {
		return common.BotUser.Username
	}
	return HubSourceDefault
}

func handleGuildSave(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	g, tmpl := web.GetBaseCPContextData(ctx)
	if err := r.ParseForm(); err != nil {
		return tmpl, err
	}
	gs := &GuildSettings{GuildID: g.ID, FeedKinds: r.Form["FeedKinds"]}
	for _, f := range []struct {
		key string
		dst *int64
	}{{"FeedChannel", &gs.FeedChannel}, {"AlertChannel", &gs.AlertChannel}, {"LogChannel", &gs.LogChannel}} {
		id := formID(r, f.key)
		if id != 0 && g.GetChannel(id) == nil {
			return tmpl, web.NewPublicError("One of the channels no longer exists. Pick it again.")
		}
		*f.dst = id
	}
	if gs.FeedChannel != 0 && len(gs.FeedKinds) == 0 {
		return tmpl, web.NewPublicError("Pick at least one kind of action for the feed, or turn the feed off.")
	}
	if err := SaveGuildSettings(ctx, gs); err != nil {
		return tmpl, err
	}
	go cplogs.RetryAddEntry(web.NewLogEntryFromContext(ctx, logSettings))
	return tmpl, nil
}

// ---- owner page (mounted under /admin by the admin plugin) ----

func RegisterOwnerRoutes(mux *goji.Mux) {
	get := web.ControllerHandler(handleOwnerGet, "halonet_owner")
	mux.Handle(pat.Get("/network"), get)
	mux.Handle(pat.Get("/network/"), get)
	mux.Handle(pat.Post("/network/create"), web.ControllerPostHandler(handleOwnerCreate, get, nil))
	mux.Handle(pat.Post("/network/regenkey"), web.ControllerPostHandler(handleOwnerRegen, get, nil))
	mux.Handle(pat.Post("/network/toggle"), web.ControllerPostHandler(handleOwnerToggle, get, nil))
	mux.Handle(pat.Post("/network/delete"), web.ControllerPostHandler(handleOwnerDelete, get, nil))
}

// OwnerPeerRow is one peer on the owner page.
type OwnerPeerRow struct {
	*Peer
	Status   string // online, offline, never, disabled
	Covered  int    // servers Halo is also in
	LastSeen string
}

func handleOwnerGet(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	ctx := r.Context()
	_, tmpl := web.GetBaseCPContextData(ctx)
	peers, err := AllPeers(ctx)
	if err != nil {
		return tmpl, err
	}
	now := time.Now()
	rows := make([]*OwnerPeerRow, 0, len(peers))
	for _, p := range peers {
		row := &OwnerPeerRow{Peer: p, Covered: haloGuildCount(p.Guilds)}
		switch {
		case !p.Enabled:
			row.Status = "disabled"
		case p.LastSeen == nil:
			row.Status = "never"
		case p.Up(now):
			row.Status = "online"
		default:
			row.Status = "offline"
		}
		if p.LastSeen != nil {
			row.LastSeen = humanAgo(now.Sub(*p.LastSeen))
		}
		rows = append(rows, row)
	}
	tmpl["Peers"] = rows
	events, err := RecentEvents(ctx, 0, 50)
	if err != nil {
		return tmpl, err
	}
	tmpl["Events"] = events
	tmpl["HubURL"] = strings.TrimRight(web.BaseURL(), "/")
	return tmpl, nil
}

// haloGuildCount counts the servers Halo is in too, from joined_guilds.
func haloGuildCount(ids []int64) int {
	if len(ids) == 0 {
		return 0
	}
	var n int
	err := common.PQ.QueryRow(`SELECT count(*) FROM joined_guilds WHERE id = ANY($1) AND left_at IS NULL`, pq.Int64Array(ids)).Scan(&n)
	if err != nil {
		return 0
	}
	return n
}

func humanAgo(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

func ownerTmpl(r *http.Request) web.TemplateData {
	_, tmpl := web.GetBaseCPContextData(r.Context())
	return tmpl
}

func handleOwnerCreate(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	tmpl := ownerTmpl(r)
	p, key, err := CreatePeer(r.Context(), r.FormValue("Name"))
	if err != nil {
		return tmpl, web.NewPublicError(err.Error())
	}
	tmpl["NewKey"] = key
	tmpl["NewKeyFor"] = p.Name
	return tmpl, nil
}

func handleOwnerRegen(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	tmpl := ownerTmpl(r)
	id := formID(r, "ID")
	key, err := RegenerateKey(r.Context(), id)
	if err != nil {
		return tmpl, web.NewPublicError(err.Error())
	}
	tmpl["NewKey"] = key
	tmpl["NewKeyFor"] = r.FormValue("Name")
	return tmpl, nil
}

func handleOwnerToggle(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	return ownerTmpl(r), SetPeerEnabled(r.Context(), formID(r, "ID"), r.FormValue("Enabled") == "true")
}

func handleOwnerDelete(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	return ownerTmpl(r), DeletePeer(r.Context(), formID(r, "ID"))
}
