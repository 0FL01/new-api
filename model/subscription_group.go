package model

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

const SubscriptionGroupPlanEnv = "LM_SUBSCRIPTION_GROUP_PLANS"

// SubscriptionGroupPlans maps an effective request group to the only
// subscription plan that requests in that group may spend. An empty variable
// preserves the upstream subscription selection behavior.
func SubscriptionGroupPlans() (map[string]int, error) {
	raw := strings.TrimSpace(os.Getenv(SubscriptionGroupPlanEnv))
	if raw == "" {
		return nil, nil
	}
	plans := make(map[string]int)
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return nil, fmt.Errorf("%s: empty entry", SubscriptionGroupPlanEnv)
		}
		group, planText, ok := strings.Cut(entry, "=")
		group = strings.TrimSpace(group)
		planText = strings.TrimSpace(planText)
		if !ok || group == "" || planText == "" {
			return nil, fmt.Errorf("%s: invalid entry %q", SubscriptionGroupPlanEnv, entry)
		}
		planID, err := strconv.Atoi(planText)
		if err != nil || planID <= 0 {
			return nil, fmt.Errorf("%s: invalid plan id in %q", SubscriptionGroupPlanEnv, entry)
		}
		if _, exists := plans[group]; exists {
			return nil, fmt.Errorf("%s: duplicate group %q", SubscriptionGroupPlanEnv, group)
		}
		plans[group] = planID
	}
	return plans, nil
}

// SubscriptionPlanIDForGroup returns the configured plan binding for group.
// configured is false when the environment has no binding for that group.
func SubscriptionPlanIDForGroup(group string) (planID int, configured bool, err error) {
	plans, err := SubscriptionGroupPlans()
	if err != nil {
		return 0, false, err
	}
	if plans == nil {
		return 0, false, nil
	}
	planID, configured = plans[strings.TrimSpace(group)]
	return planID, configured, nil
}
