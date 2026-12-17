// Run inside the patched rc.52 router package, next to node2-channel.json.
package router

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestLMNode2Isolation(t *testing.T) {
	t.Setenv("LM_CODEX_INDEX_ROUTE", relayTestModel)
	h := newRelayHarness(t)
	common.MemoryCacheEnabled = false // production: SQLite lookup, not the harness cache
	const fixture = `{"access_token":"fixture","account_id":"fixture"}`
	a := h.install(t, h.newChannel(constant.ChannelTypeCodex, fixture))
	b := h.newChannel(constant.ChannelTypeCodex, fixture)
	raw, err := os.ReadFile("node2-channel.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, b))
	require.Equal(t, constant.ChannelTypeCodex, b.Type)
	require.Equal(t, "vip", b.Group)
	require.Equal(t, fixture, b.Key)
	require.Contains(t, b.GetModels(), "gpt-6-luna")
	require.NotNil(t, b.BaseURL)
	require.Empty(t, *b.BaseURL)
	require.NoError(t, b.ValidateSettings())
	settings := b.GetSetting()
	require.Equal(t, "http://172.26.3.113:3128", settings.Proxy)
	// The fake proxy records absolute-form HTTP requests. Any direct fallback
	// would hit h.upstream, as would accidental selection of channel A.
	proxy := newFakeUpstream(t)
	settings.Proxy = proxy.URL
	b.SetSetting(settings)
	b.BaseURL = &h.upstream.URL
	b.Models = relayTestModel
	require.NoError(t, b.Insert())
	model.InitChannelCache()
	const session = "ses_12345678901234567890123456"
	const body = `{"model":"` + relayTestModel + `","input":"test","stream":true,"prompt_cache_key":"` + session + `"}`
	serve := func(w http.ResponseWriter, _ int, req capturedRequest) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"type":"response.completed","response":{"status":"completed","output":[],"usage":{"input_tokens":100,"output_tokens":10,"total_tokens":110}}}`+"\n\n")
	}
	h.upstream.respond = serve
	proxy.respond = serve
	setGroup := func(group string) {
		require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", h.userID).Update("group", group).Error)
		require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", h.tokenID).Update("group", group).Error)
	}
	setGroup(b.Group)
	result := h.post(t, "/v1/responses", body)
	require.Equal(t, 200, result.status, result.body)
	require.Contains(t, result.body, "response.completed")
	require.Equal(t, b.Id, result.log.ChannelId)
	requests := proxy.captured()
	require.Len(t, requests, 1)
	require.Equal(t, h.upstream.URL+"/backend-api/codex/responses", requests[0].URL)
	require.Equal(t, session, requests[0].Header.Get("Session-Id"))
	require.Empty(t, h.upstream.captured())
	proxy.respond = func(w http.ResponseWriter, _ int, req capturedRequest) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"results":[]}`)
	}
	index := h.post(t, "/v1/alpha/search/index", `{"commands":{"search_query":[{"q":"news"}],"response_length":"short"}}`)
	require.Equal(t, 200, index.status, index.body)
	require.Equal(t, b.Id, index.log.ChannelId)
	require.Zero(t, index.quota)
	require.Len(t, proxy.captured(), 2)
	proxy.Close()
	failure := h.post(t, "/v1/responses", body)
	require.GreaterOrEqual(t, failure.status, 500)
	require.Zero(t, failure.quota)
	require.Empty(t, h.upstream.captured())
	setGroup(a.Group)
	direct := h.post(t, "/v1/responses", body)
	require.Equal(t, 200, direct.status, direct.body)
	require.Equal(t, a.Id, direct.log.ChannelId)
	require.Len(t, h.upstream.captured(), 1)
}

func TestLMNode2SeparateBudgets(t *testing.T) {
	h := newRelayHarness(t)
	db := model.DB
	require.NoError(t, db.AutoMigrate(&model.SubscriptionPlan{}))
	t.Cleanup(func() { require.NoError(t, model.PurgeSubscriptionPlanCache()) })
	const pool = 270_000_000
	insert := func(uid int, used int64) int {
		plan := model.SubscriptionPlan{Title: "weekly", DurationUnit: "year", TotalAmount: pool, QuotaResetPeriod: "never"}
		require.NoError(t, db.Create(&plan).Error)
		require.NoError(t, db.Model(&plan).Update("enabled", false).Error)
		sub := model.UserSubscription{UserId: uid, PlanId: plan.Id, Status: "active", AmountTotal: pool,
			AmountUsed: used, EndTime: common.GetTimestamp() + 31536000}
		require.NoError(t, db.Create(&sub).Error)
		return sub.Id
	}
	insert(h.userID, pool)
	second := insert(h.userID+2, 0)
	_, err := model.PreConsumeUserSubscription("a-full", h.userID, relayTestModel, 0, 1, 0)
	require.ErrorContains(t, err, "insufficient")
	charge, err := model.PreConsumeUserSubscription("b-ok", h.userID+2, relayTestModel, 0, 17, 0)
	require.NoError(t, err)
	require.Equal(t, second, charge.UserSubscriptionId)
	require.EqualValues(t, 0, charge.AmountUsedBefore)
	require.EqualValues(t, 17, charge.AmountUsedAfter)
}

func TestLMGroupSubscriptionSelection(t *testing.T) {
	h := newRelayHarness(t)
	db := model.DB
	require.NoError(t, db.AutoMigrate(&model.SubscriptionPlan{}))
	t.Cleanup(func() { require.NoError(t, model.PurgeSubscriptionPlanCache()) })
	const pool = 10_000_000
	newPlan := func(title string) model.SubscriptionPlan {
		plan := model.SubscriptionPlan{Title: title, DurationUnit: "year", TotalAmount: pool, QuotaResetPeriod: "never"}
		require.NoError(t, db.Create(&plan).Error)
		require.NoError(t, db.Model(&plan).Update("enabled", false).Error)
		return plan
	}
	newSub := func(planID int) int {
		sub := model.UserSubscription{UserId: h.userID, PlanId: planID, Status: "active",
			AmountTotal: pool, EndTime: common.GetTimestamp() + 31536000}
		require.NoError(t, db.Create(&sub).Error)
		return sub.Id
	}
	firstPlan, secondPlan := newPlan("first"), newPlan("second")
	firstSub, secondSub := newSub(firstPlan.Id), newSub(secondPlan.Id)
	t.Setenv("LM_SUBSCRIPTION_GROUP_PLANS", fmt.Sprintf("default=%d,vip=%d", firstPlan.Id, secondPlan.Id))

	setupChannel := func(group string) {
		channel := h.newChannel(constant.ChannelTypeOpenAI, "sk-test")
		channel.Group = group
		h.install(t, channel)
	}
	setTokenGroup := func(group string) {
		require.NoError(t, db.Model(&model.Token{}).Where("id = ?", h.tokenID).Update("group", group).Error)
	}
	subscriptionID := func(outcome relayOutcome) int64 {
		require.Equal(t, http.StatusOK, outcome.status, outcome.body)
		return gjson.Get(outcome.log.Other, "subscription_id").Int()
	}
	used := func(id int) int64 {
		var sub model.UserSubscription
		require.NoError(t, db.First(&sub, id).Error)
		return sub.AmountUsed
	}

	setupChannel("default")
	setTokenGroup("")
	first := h.post(t, "/v1/chat/completions", relayTestBody)
	require.EqualValues(t, firstSub, subscriptionID(first))
	firstUsed := used(firstSub)
	require.Positive(t, firstUsed)
	require.Zero(t, used(secondSub))

	setupChannel("vip")
	setTokenGroup("vip")
	second := h.post(t, "/v1/chat/completions", relayTestBody)
	require.EqualValues(t, secondSub, subscriptionID(second))
	require.Equal(t, firstUsed, used(firstSub), "VIP must not spend the default subscription")
	secondUsed := used(secondSub)
	require.Positive(t, secondUsed)

	// Exhausted mapped subscription: fail closed, never use the other subscription or wallet.
	require.NoError(t, db.Model(&model.UserSubscription{}).Where("id = ?", secondSub).
		Update("amount_used", pool).Error)
	var user model.User
	require.NoError(t, db.First(&user, h.userID).Error)
	wallet, upstreamCount := user.Quota, len(h.upstream.captured())
	failed := h.post(t, "/v1/chat/completions", relayTestBody)
	require.Equal(t, http.StatusForbidden, failed.status, failed.body)
	require.Contains(t, failed.body, "subscription")
	require.Equal(t, upstreamCount, len(h.upstream.captured()))
	require.NoError(t, db.First(&user, h.userID).Error)
	require.Equal(t, wallet, user.Quota)
	require.Equal(t, firstUsed, used(firstSub))

	// Missing mapped subscription: still fail closed.
	require.NoError(t, db.Model(&model.UserSubscription{}).Where("id = ?", secondSub).
		Updates(map[string]any{"amount_used": 0, "status": "cancelled"}).Error)
	failed = h.post(t, "/v1/chat/completions", relayTestBody)
	require.Equal(t, http.StatusForbidden, failed.status, failed.body)
	require.NoError(t, db.First(&user, h.userID).Error)
	require.Equal(t, wallet, user.Quota)
	require.Equal(t, upstreamCount, len(h.upstream.captured()))
}

func TestLMSubscriptionGroupPlanConfigRejectsInvalidMapping(t *testing.T) {
	for _, raw := range []string{"vip", "vip=0", "vip=abc", "vip=2,", "vip=2,vip=3"} {
		t.Setenv(model.SubscriptionGroupPlanEnv, raw)
		_, _, err := model.SubscriptionPlanIDForGroup("vip")
		require.Error(t, err, raw)
	}
	t.Setenv(model.SubscriptionGroupPlanEnv, "default=1, vip=2")
	plan, configured, err := model.SubscriptionPlanIDForGroup("vip")
	require.NoError(t, err)
	require.True(t, configured)
	require.Equal(t, 2, plan)
	_, configured, err = model.SubscriptionPlanIDForGroup("other")
	require.NoError(t, err)
	require.False(t, configured)
}
