package workbuddy

import (
	"encoding/json"
	"strings"
)

// effortLadder is the shared reasoning order. Equal distance snaps upward.
var effortLadder = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// mapAccountEffort rewrites a requested level onto one this account advertises.
// The boolean is false when the request must keep the existing rejection:
// missing catalog, none on a model that cannot disable thinking, or an unknown name.
func mapAccountEffort(requested string, model *CatalogModel) (string, bool) {
	requested = strings.ToLower(strings.TrimSpace(requested))
	if requested == "" || model == nil || len(model.Efforts) == 0 {
		return "", false
	}
	if canonical, ok := advertisedEffort(requested, model.Efforts); ok {
		return canonical, true
	}
	if requested == "none" || !knownEffort(requested) {
		return "", false
	}
	if requested == "minimal" {
		if canonical, ok := advertisedEffort("low", model.Efforts); ok {
			return canonical, true
		}
		return nearestEffort(effortIndex("low"), model)
	}
	if requested == "auto" || requested == "adaptive" {
		if canonical, ok := advertisedEffort(model.DefaultEffort, model.Efforts); ok && !strings.EqualFold(canonical, "none") {
			return canonical, true
		}
		return fallbackEffort(model)
	}
	return nearestEffort(effortIndex(requested), model)
}

func knownEffort(level string) bool {
	return effortIndex(level) >= 0 || level == "auto" || level == "adaptive"
}

func effortIndex(level string) int {
	level = strings.ToLower(strings.TrimSpace(level))
	for i, name := range effortLadder {
		if name == level {
			return i
		}
	}
	return -1
}

func advertisedEffort(requested string, efforts []string) (string, bool) {
	requested = strings.ToLower(strings.TrimSpace(requested))
	if requested == "" {
		return "", false
	}
	for _, level := range efforts {
		if strings.EqualFold(strings.TrimSpace(level), requested) {
			return level, true
		}
	}
	return "", false
}

func nearestEffort(origin int, model *CatalogModel) (string, bool) {
	if origin < 0 {
		return "", false
	}
	best := ""
	bestIndex := -1
	bestDistance := len(effortLadder) + 1
	for _, level := range model.Efforts {
		index := effortIndex(level)
		if index < 0 {
			continue
		}
		distance := index - origin
		if distance < 0 {
			distance = -distance
		}
		if distance < bestDistance || (distance == bestDistance && index > bestIndex) {
			best, bestIndex, bestDistance = level, index, distance
		}
	}
	if best == "" {
		return "", false
	}
	return best, true
}

func fallbackEffort(model *CatalogModel) (string, bool) {
	best := ""
	bestIndex := -1
	hasHigh := ""
	for _, level := range model.Efforts {
		if strings.EqualFold(strings.TrimSpace(level), "none") {
			continue
		}
		index := effortIndex(level)
		if index < 0 {
			continue
		}
		if strings.EqualFold(level, "high") {
			hasHigh = level
		}
		if index > bestIndex {
			best, bestIndex = level, index
		}
	}
	if hasHigh != "" {
		return hasHigh, true
	}
	if best == "" {
		return "", false
	}
	return best, true
}

func budgetToEffort(budget float64) string {
	switch {
	case budget < 4096:
		return "low"
	case budget < 16384:
		return "high"
	default:
		return "max"
	}
}

func thinkingBudget(thinking map[string]json.RawMessage) (float64, bool) {
	raw := thinking["budget_tokens"]
	if !nonemptyChatValue(raw) {
		return 0, false
	}
	var budget float64
	if json.Unmarshal(raw, &budget) != nil || budget <= 0 {
		return 0, false
	}
	return budget, true
}

// absorbChatThinking turns a translated thinking control into reasoning_effort
// before the Chat path rejects leftover thinking budgets. disabled is not rewritten.
func absorbChatThinking(body map[string]json.RawMessage) error {
	raw := body["thinking"]
	if !nonemptyChatValue(raw) {
		return nil
	}
	reject := func() error {
		return failure("unsupported_feature", "Chat execution does not support image generation, audio, or thinking budgets", 400)
	}
	var thinking map[string]json.RawMessage
	if json.Unmarshal(raw, &thinking) != nil || thinking == nil {
		return reject()
	}
	var kind string
	if rawKind, exists := thinking["type"]; exists && nonemptyChatValue(rawKind) && json.Unmarshal(rawKind, &kind) != nil {
		return reject()
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "disabled" {
		return reject()
	}
	requested := "auto"
	if budget, ok := thinkingBudget(thinking); ok {
		requested = budgetToEffort(budget)
	} else if kind != "" && kind != "adaptive" && kind != "enabled" {
		return reject()
	}
	if existing := body["reasoning_effort"]; nonemptyChatValue(existing) {
		delete(body, "thinking")
		return nil
	}
	encoded, err := json.Marshal(requested)
	if err != nil {
		return failure("invalid_request", "cannot encode the model reasoning effort", 400)
	}
	body["reasoning_effort"] = encoded
	delete(body, "thinking")
	return nil
}

func encodeEffort(level string) (json.RawMessage, error) {
	encoded, err := json.Marshal(level)
	if err != nil {
		return nil, failure("invalid_request", "cannot encode the model reasoning effort", 400)
	}
	return encoded, nil
}

func rewriteMappedEffort(current string, model *CatalogModel) (string, bool, error) {
	mapped, ok := mapAccountEffort(current, model)
	if !ok {
		return "", false, failure("unsupported_feature", "the selected account model does not advertise the requested reasoning effort", 400)
	}
	return mapped, mapped != current, nil
}

func rewriteOpenAIEffort(body map[string]json.RawMessage, model *CatalogModel) (bool, error) {
	changed := false
	if raw, exists := body["reasoning_effort"]; exists && nonemptyChatValue(raw) {
		var effort string
		if json.Unmarshal(raw, &effort) != nil {
			return false, nil
		}
		mapped, updated, err := rewriteMappedEffort(effort, model)
		if err != nil {
			return false, err
		}
		if updated {
			encoded, err := encodeEffort(mapped)
			if err != nil {
				return false, err
			}
			body["reasoning_effort"] = encoded
			changed = true
		}
	}
	raw := body["reasoning"]
	if !nonemptyChatValue(raw) {
		return changed, nil
	}
	var reasoning map[string]json.RawMessage
	if json.Unmarshal(raw, &reasoning) != nil || reasoning == nil {
		return changed, nil
	}
	effortRaw, exists := reasoning["effort"]
	if !exists || !nonemptyChatValue(effortRaw) {
		return changed, nil
	}
	var effort string
	if json.Unmarshal(effortRaw, &effort) != nil {
		return changed, nil
	}
	mapped, updated, err := rewriteMappedEffort(effort, model)
	if err != nil {
		return false, err
	}
	if !updated {
		return changed, nil
	}
	encoded, err := encodeEffort(mapped)
	if err != nil {
		return false, err
	}
	reasoning["effort"] = encoded
	rewritten, err := json.Marshal(reasoning)
	if err != nil {
		return false, failure("invalid_request", "cannot encode the model reasoning effort", 400)
	}
	body["reasoning"] = rewritten
	return true, nil
}

func rewriteClaudeEffort(body map[string]json.RawMessage, model *CatalogModel) (bool, error) {
	var config map[string]json.RawMessage
	if raw := body["output_config"]; nonemptyChatValue(raw) {
		if json.Unmarshal(raw, &config) != nil {
			return false, nil
		}
	}
	hasEffort := false
	changed := false
	if config != nil {
		if raw, exists := config["effort"]; exists && nonemptyChatValue(raw) {
			var effort string
			if json.Unmarshal(raw, &effort) != nil {
				return false, nil
			}
			hasEffort = true
			if !strings.EqualFold(strings.TrimSpace(effort), "none") {
				mapped, updated, err := rewriteMappedEffort(effort, model)
				if err != nil {
					return false, err
				}
				if updated {
					encoded, err := encodeEffort(mapped)
					if err != nil {
						return false, err
					}
					config["effort"] = encoded
					changed = true
				}
			}
		}
	}
	if !hasEffort {
		var thinking map[string]json.RawMessage
		var kind string
		if raw := body["thinking"]; nonemptyChatValue(raw) && json.Unmarshal(raw, &thinking) == nil && thinking != nil && json.Unmarshal(thinking["type"], &kind) == nil && strings.EqualFold(strings.TrimSpace(kind), "adaptive") {
			mapped, ok := mapAccountEffort("auto", model)
			if ok && !strings.EqualFold(mapped, "none") {
				if config == nil {
					config = map[string]json.RawMessage{}
				}
				encoded, err := encodeEffort(mapped)
				if err != nil {
					return false, err
				}
				config["effort"] = encoded
				changed = true
			}
		}
	}
	if !changed {
		return false, nil
	}
	rewritten, err := json.Marshal(config)
	if err != nil {
		return false, failure("invalid_request", "cannot encode the model reasoning effort", 400)
	}
	body["output_config"] = rewritten
	return true, nil
}

func rewriteGeminiEffort(body map[string]json.RawMessage, model *CatalogModel) (bool, error) {
	var generation map[string]json.RawMessage
	if json.Unmarshal(body["generationConfig"], &generation) != nil || generation == nil {
		return false, nil
	}
	var thinking map[string]json.RawMessage
	if json.Unmarshal(generation["thinkingConfig"], &thinking) != nil || thinking == nil {
		return false, nil
	}
	key := "thinkingLevel"
	raw, exists := thinking[key]
	if !exists {
		key = "thinking_level"
		raw, exists = thinking[key]
	}
	if !exists || !nonemptyChatValue(raw) {
		return false, nil
	}
	var level string
	if json.Unmarshal(raw, &level) != nil {
		return false, nil
	}
	if strings.EqualFold(strings.TrimSpace(level), "none") {
		return false, nil
	}
	mapped, updated, err := rewriteMappedEffort(level, model)
	if err != nil {
		return false, err
	}
	if !updated {
		return false, nil
	}
	encoded, err := encodeEffort(mapped)
	if err != nil {
		return false, err
	}
	thinking[key] = encoded
	generation["thinkingConfig"], err = json.Marshal(thinking)
	if err != nil {
		return false, failure("invalid_request", "cannot encode the model reasoning effort", 400)
	}
	body["generationConfig"], err = json.Marshal(generation)
	if err != nil {
		return false, failure("invalid_request", "cannot encode the model reasoning effort", 400)
	}
	return true, nil
}

func rewriteSourceEffort(source string, body map[string]json.RawMessage, model *CatalogModel) (bool, error) {
	switch source {
	case "openai", "openai-response":
		return rewriteOpenAIEffort(body, model)
	case "claude":
		return rewriteClaudeEffort(body, model)
	case "gemini":
		return rewriteGeminiEffort(body, model)
	default:
		return false, nil
	}
}

func writeChatEffort(body map[string]json.RawMessage, mapped string, top, nested bool) error {
	encoded, err := encodeEffort(mapped)
	if err != nil {
		return err
	}
	if top {
		body["reasoning_effort"] = encoded
	}
	if !nested {
		return nil
	}
	var reasoning map[string]json.RawMessage
	if json.Unmarshal(body["reasoning"], &reasoning) != nil || reasoning == nil {
		return nil
	}
	if _, exists := reasoning["effort"]; !exists {
		return nil
	}
	reasoning["effort"] = encoded
	rewritten, err := json.Marshal(reasoning)
	if err != nil {
		return failure("invalid_request", "cannot encode the model reasoning effort", 400)
	}
	body["reasoning"] = rewritten
	return nil
}
