package admin

// Owner-only premium management: list every slot and code, generate codes,
// grant slots directly, detach slots from servers, and revoke them.

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"emperror.dev/errors"
	"github.com/botlabs-gg/yagpdb/v2/common"
	"github.com/botlabs-gg/yagpdb/v2/premium"
	"github.com/botlabs-gg/yagpdb/v2/premium/models"
	"github.com/botlabs-gg/yagpdb/v2/web"
	"github.com/lib/pq"
	"github.com/volatiletech/sqlboiler/v4/queries/qm"
)

const maxCodesPerGenerate = 25

// OwnerSlotRow is one premium slot as shown in the owner panel.
type OwnerSlotRow struct {
	ID        int64
	UserID    int64
	GuildID   int64
	GuildName string
	Title     string
	Message   string
	Source    string
	Code      string
	Tier      string
	Permanent bool
	TimeLeft  string
	CreatedAt time.Time
	DeletesAt string
}

// OwnerCodeRow is one code that nobody has redeemed yet.
type OwnerCodeRow struct {
	ID        int64
	Code      string
	Message   string
	Permanent bool
	Duration  string
	CreatedAt time.Time
}

func (p *Plugin) handleGetPremium(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	_, tmpl := web.GetBaseCPContextData(r.Context())
	ctx := r.Context()

	slots, err := models.PremiumSlots(qm.OrderBy("id desc")).AllG(ctx)
	if err != nil {
		return tmpl, errors.WithMessage(err, "load premium slots")
	}

	codes, err := models.PremiumCodes(qm.OrderBy("id desc")).AllG(ctx)
	if err != nil {
		return tmpl, errors.WithMessage(err, "load premium codes")
	}

	codeBySlot := make(map[int64]string)
	unused := make([]*OwnerCodeRow, 0)
	for _, c := range codes {
		if c.SlotID.Valid {
			codeBySlot[c.SlotID.Int64] = c.Code
			continue
		}

		unused = append(unused, &OwnerCodeRow{
			ID:        c.ID,
			Code:      c.Code,
			Message:   c.Message,
			Permanent: c.Permanent,
			Duration:  formatPremiumDuration(time.Duration(c.Duration), c.Permanent),
			CreatedAt: c.CreatedAt,
		})
	}

	guildIDs := make([]int64, 0, len(slots))
	for _, s := range slots {
		if s.GuildID.Valid {
			guildIDs = append(guildIDs, s.GuildID.Int64)
		}
	}
	guildNames := lookupGuildNames(ctx, guildIDs)

	rows := make([]*OwnerSlotRow, 0, len(slots))
	attached := 0
	for _, s := range slots {
		row := &OwnerSlotRow{
			ID:        s.ID,
			UserID:    s.UserID,
			Title:     s.Title,
			Message:   s.Message,
			Source:    s.Source,
			Code:      codeBySlot[s.ID],
			Tier:      premium.PremiumTier(s.Tier).String(),
			Permanent: s.Permanent,
			TimeLeft:  formatPremiumDuration(premium.SlotDurationLeft(s), s.Permanent),
			CreatedAt: s.CreatedAt,
		}

		if s.GuildID.Valid {
			attached++
			row.GuildID = s.GuildID.Int64
			row.GuildName = guildNames[s.GuildID.Int64]
		}

		if s.DeletesAt.Valid {
			row.DeletesAt = s.DeletesAt.Time.UTC().Format("2006-01-02 15:04 MST")
		}

		rows = append(rows, row)
	}

	tmpl["PremiumSlots"] = rows
	tmpl["UnusedCodes"] = unused
	tmpl["AttachedCount"] = attached
	tmpl["MaxCodesPerGenerate"] = maxCodesPerGenerate

	return tmpl, nil
}

// lookupGuildNames maps server IDs to the names the bot last saw. Missing
// names (the bot has left, or the table is empty) are simply left out.
func lookupGuildNames(ctx context.Context, ids []int64) map[int64]string {
	names := make(map[int64]string, len(ids))
	if len(ids) == 0 {
		return names
	}

	rows, err := common.PQ.QueryContext(ctx, "SELECT id, name FROM joined_guilds WHERE id = ANY($1)", pq.Array(ids))
	if err != nil {
		logger.WithError(err).Warn("owner panel: failed looking up guild names")
		return names
	}
	defer rows.Close()

	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err == nil {
			names[id] = name
		}
	}

	return names
}

func formatPremiumDuration(d time.Duration, permanent bool) string {
	if permanent || d < 0 {
		return "Permanent"
	}

	if d <= 0 {
		return "Expired"
	}

	days := int(d / (24 * time.Hour))
	hours := int((d % (24 * time.Hour)) / time.Hour)
	if days > 0 {
		return fmt.Sprintf("%dd %dh", days, hours)
	}

	return fmt.Sprintf("%dh %dm", hours, int((d%time.Hour)/time.Minute))
}

// parseOwnerDuration accepts "0", "permanent" or empty for permanent, or a
// YAGPDB duration like "30d" or "1w2d".
func parseOwnerDuration(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(strings.ToLower(raw))
	if raw == "" || raw == "0" || raw == "permanent" || raw == "perm" {
		return -1, nil
	}

	d, err := common.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, errors.New("Invalid duration. Use 0 for permanent, or something like 30d, 1w or 12h.")
	}

	return d, nil
}

func formInt64(r *http.Request, key string) (int64, bool) {
	v, err := strconv.ParseInt(strings.TrimSpace(r.FormValue(key)), 10, 64)
	return v, err == nil && v > 0
}

func (p *Plugin) handleGenerateCodes(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	_, tmpl := web.GetBaseCPContextData(r.Context())

	duration, err := parseOwnerDuration(r.FormValue("duration"))
	if err != nil {
		return tmpl.AddAlerts(web.ErrorAlert(err.Error())), nil
	}

	count, ok := formInt64(r, "count")
	if !ok || count > maxCodesPerGenerate {
		return tmpl.AddAlerts(web.ErrorAlert(fmt.Sprintf("Count must be between 1 and %d", maxCodesPerGenerate))), nil
	}

	note := strings.TrimSpace(r.FormValue("note"))
	if note == "" {
		return tmpl.AddAlerts(web.ErrorAlert("Add a note so you know who the code is for")), nil
	}

	generated := make([]string, 0, count)
	for i := int64(0); i < count; i++ {
		code, err := premium.TryRetryGenerateCode(r.Context(), note, duration)
		if err != nil {
			tmpl["GeneratedCodes"] = generated
			return tmpl, errors.WithMessage(err, "generate code")
		}
		generated = append(generated, code.Code)
	}

	tmpl["GeneratedCodes"] = generated
	return tmpl, nil
}

func (p *Plugin) handleDeleteCode(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	_, tmpl := web.GetBaseCPContextData(r.Context())

	id, ok := formInt64(r, "code_id")
	if !ok {
		return tmpl.AddAlerts(web.ErrorAlert("Invalid code")), nil
	}

	// Only unredeemed codes; redeemed ones are removed by revoking their slot.
	n, err := models.PremiumCodes(qm.Where("id = ? AND slot_id IS NULL", id)).DeleteAll(r.Context(), common.PQ)
	if err != nil {
		return tmpl, errors.WithMessage(err, "delete code")
	}

	if n == 0 {
		return tmpl.AddAlerts(web.ErrorAlert("That code was already redeemed or deleted. Revoke its slot instead.")), nil
	}

	return tmpl, nil
}

func (p *Plugin) handleGrantSlot(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	_, tmpl := web.GetBaseCPContextData(r.Context())

	userID, ok := formInt64(r, "user_id")
	if !ok {
		return tmpl.AddAlerts(web.ErrorAlert("Enter the user's Discord ID (a long number, not their username)")), nil
	}

	duration, err := parseOwnerDuration(r.FormValue("duration"))
	if err != nil {
		return tmpl.AddAlerts(web.ErrorAlert(err.Error())), nil
	}

	note := strings.TrimSpace(r.FormValue("note"))
	if note == "" {
		note = "Granted by the bot owner"
	}

	_, err = premium.CreatePremiumSlot(r.Context(), common.PQ, userID, premium.PremiumSourceTypeCode,
		"Granted slot", note, 0, duration, premium.PremiumTierPremium)
	if err != nil {
		return tmpl, errors.WithMessage(err, "create slot")
	}

	return tmpl, nil
}

func findSlot(ctx context.Context, exec *sql.Tx, id int64) (*models.PremiumSlot, error) {
	q := models.PremiumSlots(qm.Where("id = ?", id))
	if exec != nil {
		return q.One(ctx, exec)
	}
	return q.OneG(ctx)
}

func (p *Plugin) handleDetachSlot(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	_, tmpl := web.GetBaseCPContextData(r.Context())

	id, ok := formInt64(r, "slot_id")
	if !ok {
		return tmpl.AddAlerts(web.ErrorAlert("Invalid slot")), nil
	}

	slot, err := findSlot(r.Context(), nil, id)
	if err == sql.ErrNoRows {
		return tmpl.AddAlerts(web.ErrorAlert("Slot not found")), nil
	} else if err != nil {
		return tmpl, err
	}

	err = premium.DetachSlotFromGuild(r.Context(), common.PQ, slot.ID, slot.UserID)
	return tmpl, err
}

func (p *Plugin) handleRevokeSlot(w http.ResponseWriter, r *http.Request) (web.TemplateData, error) {
	_, tmpl := web.GetBaseCPContextData(r.Context())
	ctx := r.Context()

	id, ok := formInt64(r, "slot_id")
	if !ok {
		return tmpl.AddAlerts(web.ErrorAlert("Invalid slot")), nil
	}

	tx, err := common.PQ.BeginTx(ctx, nil)
	if err != nil {
		return tmpl, errors.WithStackIf(err)
	}
	defer tx.Rollback()

	slot, err := findSlot(ctx, tx, id)
	if err == sql.ErrNoRows {
		return tmpl.AddAlerts(web.ErrorAlert("Slot not found")), nil
	} else if err != nil {
		return tmpl, err
	}

	// Detach first so RemovePremiumSlots doesn't move the server's premium onto
	// another of the user's free slots; revoking should end it.
	if slot.GuildID.Valid {
		if err = premium.DetachSlotFromGuild(ctx, tx, slot.ID, slot.UserID); err != nil {
			return tmpl, errors.WithMessage(err, "detach")
		}
	}

	if err = premium.RemovePremiumSlots(ctx, tx, slot.UserID, []int64{slot.ID}); err != nil {
		return tmpl, errors.WithMessage(err, "remove slot")
	}

	if err = tx.Commit(); err != nil {
		return tmpl, errors.WithStackIf(err)
	}

	return tmpl, nil
}
