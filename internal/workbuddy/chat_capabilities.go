package workbuddy

import (
	"bytes"
	"encoding/json"
	"slices"
)

// accountChatModel reads only the selected identity's successful discovery.
// Global registry metadata cannot authorize another account's input capability.
func accountChatModel(stored credential, authID, modelID string) *CatalogModel {
	if stored.ModelDiscoveryFailure != "" || !validModelSnapshot(stored.ModelSnapshot, authID, stored.Site) {
		return nil
	}
	for i := range stored.ModelSnapshot.Models {
		if stored.ModelSnapshot.Models[i].ID == modelID {
			return &stored.ModelSnapshot.Models[i]
		}
	}
	return nil
}

// applyChatEffort normalizes explicit chat effort onto an advertised account
// level and, when no explicit level was named, applies the account default.
// The normalized profile is written back in place.
func applyChatEffort(body map[string]json.RawMessage, model *CatalogModel) error {
	invalid := func() error {
		return failure("invalid_request", "Chat reasoning effort must name one supported account model level", 400)
	}
	result, err := normalizeChatEffort(body, model)
	if err != nil {
		return err
	}
	if result.named {
		return nil
	}
	if model == nil || model.DefaultEffort == "" || !slices.Contains(model.Efforts, model.DefaultEffort) {
		return nil
	}
	limit, exists := body["max_tokens"]
	if !exists || !chatHasJSONValue(limit) {
		limit = body["max_completion_tokens"]
	}
	limit = bytes.TrimSpace(limit)
	if len(limit) > 0 && (limit[0] == '-' || limit[0] >= '0' && limit[0] <= '9') {
		var number json.Number
		if json.Unmarshal(limit, &number) != nil {
			return invalid()
		}
		value, err := number.Float64()
		if err != nil {
			return invalid()
		}
		if value > 0 && value <= 1024 {
			return nil
		}
	}
	encoded, err := json.Marshal(model.DefaultEffort)
	if err != nil {
		return failure("invalid_request", "cannot encode the model reasoning effort", 400)
	}
	body["reasoning_effort"] = encoded
	return nil
}

func validateChatImagePart(part map[string]json.RawMessage) error {
	var image map[string]json.RawMessage
	var address string
	if json.Unmarshal(part["image_url"], &image) != nil || image == nil || json.Unmarshal(image["url"], &address) != nil || address == "" {
		return failure("invalid_request", "Chat image_url parts require a nonempty URL string", 400)
	}
	if raw, exists := image["detail"]; exists {
		var detail string
		if json.Unmarshal(raw, &detail) != nil || detail == "" {
			return failure("invalid_request", "Chat image detail must be a string", 400)
		}
	}
	return nil
}
