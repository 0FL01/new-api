package model

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
)

// The weekly synchronizer writes this private receipt after a successful probe
// and commit, including when the subscription deadline has not moved.
type lmReceipt struct {
	Owner  int              `json:"user_id"`
	Group  string           `json:"group"`
	Plan   int              `json:"plan_id"`
	Limits map[string]int64 `json:"limits"`
	Window lmWindow         `json:"window"`
}

type lmWindow struct {
	Start    int64 `json:"start"`
	End      int64 `json:"end"`
	SyncedAt int64 `json:"synced_at"`
}

type lmQuota struct {
	BaseLimit         int64 `json:"base_limit"`
	Adjustment        int64 `json:"adjustment"`
	ForecastAvailable bool  `json:"forecast_available"`
	DetailsAvailable  bool  `json:"details_available"`
}

type lmCharge struct {
	ModelName string `json:"id"`
	Used      int64  `json:"used"`
	Requests  int64  `json:"requests"`
}

type LMUsage struct {
	SchemaVersion int         `json:"schema_version"`
	Window        lmWindow    `json:"window"`
	Quota         lmQuota     `json:"quota"`
	Models        *[]lmCharge `json:"models,omitempty"`
}

// PersonalLMUsage is advisory only. Unknown routing, stale sync or unavailable
// logs must never change the normal usage response or affect billing.
func PersonalLMUsage(ctx context.Context, token *Token, details bool) *LMUsage {
	now := time.Now().Unix()
	if token.UnlimitedQuota || token.CrossGroupRetry || token.UsedQuota < 0 ||
		(token.Status != common.TokenStatusEnabled && token.Status != common.TokenStatusExhausted) ||
		(token.ExpiredTime != -1 && token.ExpiredTime <= now) {
		return nil
	}
	group := token.Group
	if group == "" {
		var err error
		group, err = GetUserGroup(token.UserId, false)
		if err != nil {
			return nil
		}
	}
	plan, mapped, err := SubscriptionPlanIDForGroup(group)
	if err != nil || !mapped || group == "auto" {
		return nil
	}
	var subs []UserSubscription
	err = DB.WithContext(ctx).Where("user_id = ? AND plan_id = ? AND status = ? AND end_time > ?", token.UserId, plan, "active", now).Limit(2).Find(&subs).Error
	if err != nil || len(subs) != 1 {
		return nil
	}
	sub := subs[0]
	dir := common.GetEnvOrDefaultString("LM_USAGE_DIR", "/data")
	raw, err := os.ReadFile(filepath.Join(dir, "lm-usage-"+strconv.Itoa(sub.Id)+".json"))
	var receipt lmReceipt
	if err != nil || common.Unmarshal(raw, &receipt) != nil {
		return nil
	}
	w := receipt.Window
	base := receipt.Limits[strconv.Itoa(token.Id)]
	if receipt.Group != group || receipt.Plan != plan || receipt.Owner != token.UserId || base <= 0 ||
		w.Start != sub.LastResetTime || w.End != sub.NextResetTime || w.Start <= 0 || w.Start > w.SyncedAt ||
		w.SyncedAt > now || w.SyncedAt <= now-45*60 || w.End <= now {
		return nil
	}
	adjustment := int64(token.RemainQuota) + int64(token.UsedQuota) - base
	usage := &LMUsage{SchemaVersion: 1, Window: w, Quota: lmQuota{BaseLimit: base, Adjustment: adjustment}}
	if adjustment != 0 {
		return usage
	}

	// Filter by subscription, not log owner/group: historical charges keep
	// those old values after a pool migration. Never fetch log bodies or page
	// through /api/log/token (which returns only the most recent records).
	q := LOG_DB.WithContext(ctx).Model(&Log{}).Where("token_id = ? AND type = ? AND created_at >= ? AND created_at <= ? AND quota > 0", token.Id, LogTypeConsume, w.Start, now)
	switch common.LogDatabaseType() {
	case common.DatabaseTypeSQLite:
		q = q.Where("json_extract(other, '$.billing_source') = 'subscription' AND json_extract(other, '$.subscription_id') = ?", sub.Id)
	case common.DatabaseTypeMySQL:
		q = q.Where("JSON_UNQUOTE(JSON_EXTRACT(other, '$.billing_source')) = 'subscription' AND JSON_UNQUOTE(JSON_EXTRACT(other, '$.subscription_id')) = ?", strconv.Itoa(sub.Id))
	case common.DatabaseTypePostgreSQL:
		q = q.Where("other::jsonb->>'billing_source' = 'subscription' AND other::jsonb->>'subscription_id' = ?", strconv.Itoa(sub.Id))
	default:
		return usage
	}
	rows := []lmCharge{}
	if details {
		q = q.Select("model_name, SUM(quota) AS used, COUNT(*) AS requests").Group("model_name").Order("used DESC, model_name ASC")
	} else {
		q = q.Select("COALESCE(SUM(quota), 0) AS used")
	}
	if q.Scan(&rows).Error != nil {
		return usage
	}
	left := int64(token.UsedQuota)
	for _, row := range rows {
		if row.Used < 0 || row.Used > left || (details && row.ModelName == "") {
			return usage
		}
		left -= row.Used
	}
	// A reset within this window, missing logs or an unsettled reservation:
	// the token is authoritative but extrapolating its rate is not justified.
	if left != 0 {
		return usage
	}
	usage.Quota.ForecastAvailable = true
	usage.Quota.DetailsAvailable = true
	if details {
		usage.Models = &rows
	}
	return usage
}
