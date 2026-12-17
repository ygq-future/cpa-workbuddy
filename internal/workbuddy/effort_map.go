package workbuddy

import (
	"encoding/json"
	"slices"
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
		if index <= 0 {
			// Positive requests must never snap down to none: off is a
			// different contract from a weak thinking budget.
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

func encodeEffort(level string) (json.RawMessage, error) {
	encoded, err := json.Marshal(level)
	if err != nil {
		return nil, failure("invalid_request", "cannot encode the model reasoning effort", 400)
	}
	return encoded, nil
}

type chatEffortNormalization struct {
	changed bool
	named   bool
}

// normalizeChatEffort maps explicit reasoning_effort / reasoning.effort values
// onto advertised account levels in place. Conflicts are checked on the
// original request values before mapping, and the default is not inserted here.
func normalizeChatEffort(body map[string]json.RawMessage, model *CatalogModel) (chatEffortNormalization, error) {
	invalid := func() error {
		return failure("invalid_request", "Chat reasoning effort must name one supported account model level", 400)
	}
	unsupported := func() error {
		return failure("unsupported_feature", "the selected account model does not advertise the requested reasoning effort", 400)
	}
	var result chatEffortNormalization
	var topValue, nestedValue string
	topExplicit := false
	nestedExplicit := false
	readEffort := func(raw json.RawMessage, nested bool) error {
		result.named = true
		if !nonemptyChatValue(raw) {
			return nil
		}
		var effort string
		if json.Unmarshal(raw, &effort) != nil {
			return invalid()
		}
		if topExplicit && topValue != effort {
			return invalid()
		}
		if nestedExplicit && nestedValue != effort {
			return invalid()
		}
		if nested {
			nestedValue = effort
			nestedExplicit = true
		} else {
			topValue = effort
			topExplicit = true
		}
		return nil
	}
	if raw, exists := body["reasoning_effort"]; exists {
		if err := readEffort(raw, false); err != nil {
			return result, err
		}
	}
	var reasoning map[string]json.RawMessage
	if raw := body["reasoning"]; nonemptyChatValue(raw) {
		if json.Unmarshal(raw, &reasoning) != nil || reasoning == nil {
			return result, invalid()
		}
		for _, value := range reasoning {
			if nonemptyChatValue(value) && (model == nil || len(model.Efforts) == 0) {
				return result, failure("unsupported_feature", "the selected account model does not advertise reasoning controls", 400)
			}
		}
		if raw, exists := reasoning["effort"]; exists {
			if err := readEffort(raw, true); err != nil {
				return result, err
			}
		}
	}
	explicit := topValue
	if !topExplicit {
		explicit = nestedValue
	}
	if !topExplicit && !nestedExplicit {
		return result, nil
	}
	mapped, ok := mapAccountEffort(explicit, model)
	if !ok {
		return result, unsupported()
	}
	encoded, err := encodeEffort(mapped)
	if err != nil {
		return result, err
	}
	if topExplicit && topValue != mapped {
		body["reasoning_effort"] = encoded
		result.changed = true
	}
	if nestedExplicit && nestedValue != mapped {
		reasoning["effort"] = encoded
		rewritten, err := json.Marshal(reasoning)
		if err != nil {
			return result, failure("invalid_request", "cannot encode the model reasoning effort", 400)
		}
		body["reasoning"] = rewritten
		result.changed = true
	}
	return result, nil
}

type claudeEffortPolicy struct {
	rejectMalformed bool
	rejectNone      bool
}

var (
	translatedClaudeEffort = claudeEffortPolicy{}
	nativeClaudeEffort     = claudeEffortPolicy{rejectMalformed: true, rejectNone: true}
)

// normalizeClaudeEffort maps output_config.effort onto an advertised level and
// fills the account default when adaptive thinking has no explicit effort.
// Native Messages rejects malformed controls and effort "none"; translated
// requests leave malformed controls for the SDK translator.
func normalizeClaudeEffort(body map[string]json.RawMessage, model *CatalogModel, policy claudeEffortPolicy) (bool, error) {
	invalid := func() error {
		return failure("invalid_request", "invalid native Messages thinking or effort controls", 400)
	}
	unsupported := func() error {
		return failure("unsupported_feature", "the selected account model does not advertise this Messages effort", 400)
	}
	unsupportedThinking := func() error {
		return failure("unsupported_feature", "the selected account model does not advertise this thinking control", 400)
	}
	var config map[string]json.RawMessage
	if raw := body["output_config"]; nonemptyChatValue(raw) {
		if json.Unmarshal(raw, &config) != nil || config == nil {
			if policy.rejectMalformed {
				return false, invalid()
			}
			return false, nil
		}
	}
	changed := false
	hasEffort := false
	if config != nil {
		if raw, exists := config["effort"]; exists && nonemptyChatValue(raw) {
			var effort string
			if json.Unmarshal(raw, &effort) != nil {
				if policy.rejectMalformed {
					return false, invalid()
				}
				return false, nil
			}
			hasEffort = true
			if policy.rejectNone && (strings.EqualFold(strings.TrimSpace(effort), "none") || model == nil) {
				return false, unsupported()
			}
			mapped, ok := mapAccountEffort(effort, model)
			if !ok || policy.rejectNone && strings.EqualFold(mapped, "none") {
				return false, unsupported()
			}
			if mapped != effort {
				encoded, err := encodeEffort(mapped)
				if err != nil {
					return false, err
				}
				config["effort"] = encoded
				changed = true
			}
		}
	}
	if raw := body["thinking"]; nonemptyChatValue(raw) {
		var thinking map[string]json.RawMessage
		var kind string
		if json.Unmarshal(raw, &thinking) != nil || thinking == nil || json.Unmarshal(thinking["type"], &kind) != nil || kind == "" {
			if policy.rejectMalformed {
				return false, invalid()
			}
		} else if policy.rejectMalformed && (model == nil || len(model.Efforts) == 0 || strings.EqualFold(kind, "disabled") && !slices.Contains(model.Efforts, "none")) {
			return false, unsupportedThinking()
		} else if strings.EqualFold(strings.TrimSpace(kind), "adaptive") && !hasEffort {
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
		if policy.rejectMalformed {
			return false, invalid()
		}
		return false, failure("invalid_request", "cannot encode the model reasoning effort", 400)
	}
	body["output_config"] = rewritten
	return true, nil
}

func rewriteOpenAIEffort(body map[string]json.RawMessage, model *CatalogModel, promote bool) (bool, error) {
	result, err := normalizeChatEffort(body, model)
	if err != nil {
		return false, err
	}
	changed := result.changed
	if promote {
		var reasoning map[string]json.RawMessage
		if json.Unmarshal(body["reasoning"], &reasoning) == nil {
			if effort, exists := reasoning["effort"]; exists && nonemptyChatValue(effort) {
				if _, present := body["reasoning_effort"]; !present {
					body["reasoning_effort"] = effort
					changed = true
				}
			}
		}
	}
	return changed, nil
}

func decodeJSONObject(raw json.RawMessage) map[string]json.RawMessage {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return nil
	}
	return object
}

func rewriteGeminiEffort(body map[string]json.RawMessage, model *CatalogModel) (bool, error) {
	generation := decodeJSONObject(body["generationConfig"])
	if generation == nil {
		return false, nil
	}
	thinking := decodeJSONObject(generation["thinkingConfig"])
	if thinking == nil {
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
		return false, failure("invalid_request", "Chat reasoning effort must name one supported account model level", 400)
	}
	mapped, ok := mapAccountEffort(level, model)
	if !ok {
		return false, failure("unsupported_feature", "the selected account model does not advertise the requested reasoning effort", 400)
	}
	if mapped == level {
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
	case "openai":
		return rewriteOpenAIEffort(body, model, true)
	case "openai-response":
		return rewriteOpenAIEffort(body, model, false)
	case "claude":
		return normalizeClaudeEffort(body, model, translatedClaudeEffort)
	case "gemini":
		return rewriteGeminiEffort(body, model)
	default:
		return false, nil
	}
}
