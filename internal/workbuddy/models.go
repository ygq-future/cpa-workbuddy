package workbuddy

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"reflect"
	"slices"
	"time"
)

// ModelInfo contains only the account metadata expressible by CPA. Execution
// capability fields are populated by the slices that implement those paths.
type ModelInfo struct {
	ID                        string
	Object                    string
	OwnedBy                   string
	Type                      string
	DisplayName               string
	Name                      string
	ContextLength             int64
	InputTokenLimit           int64
	OutputTokenLimit          int64
	MaxCompletionTokens       int64
	SupportedInputModalities  []string
	SupportedOutputModalities []string
	Thinking                  *ThinkingSupport
}

// ThinkingSupport mirrors CPA's named-level and disable controls.
type ThinkingSupport struct {
	ZeroAllowed bool
	Levels      []string
}

type ModelResponse struct {
	Provider   string
	Models     []ModelInfo
	AuthUpdate AuthData
}

type modelSnapshot struct {
	AuthID      string            `json:"auth_id"`
	Site        string            `json:"site"`
	CapturedAt  time.Time         `json:"captured_at"`
	Models      []CatalogModel    `json:"models"`
	FreeHistory *modelFreeHistory `json:"free_history,omitempty"`
}

func newModelSnapshot(prev *modelSnapshot, authID, siteID string, models []CatalogModel, capturedAt time.Time, cfg PluginConfig) *modelSnapshot {
	return &modelSnapshot{
		AuthID:      authID,
		Site:        siteID,
		CapturedAt:  capturedAt,
		Models:      models,
		FreeHistory: buildModelFreeHistory(prev, authID, siteID, models, cfg),
	}
}

type authModelRequest struct {
	AuthID         string
	AuthProvider   string
	StorageJSON    []byte
	Metadata       map[string]any
	HostCallbackID string `json:"host_callback_id"`
}

func (s *Service) models(ctx context.Context, method string, raw []byte, call func(string, []byte) ([]byte, error)) (ModelResponse, error) {
	result := ModelResponse{Provider: provider, Models: []ModelInfo{}}
	var req authModelRequest
	if err := decode(raw, &req); err != nil {
		return result, err
	}
	if method == "model.static" {
		return result, nil
	}
	return s.discoverModels(ctx, req, call)
}

func (s *Service) discoverModels(ctx context.Context, req authModelRequest, call func(string, []byte) ([]byte, error)) (ModelResponse, error) {
	return s.discoverModelsWithMode(ctx, req, call, true)
}

func (s *Service) discoverModelsWithoutRenew(ctx context.Context, req authModelRequest, call func(string, []byte) ([]byte, error)) (ModelResponse, error) {
	return s.discoverModelsWithMode(ctx, req, call, false)
}

func (s *Service) discoverModelsWithMode(ctx context.Context, req authModelRequest, call func(string, []byte) ([]byte, error), allowRenew bool) (ModelResponse, error) {
	result := ModelResponse{Provider: provider, Models: []ModelInfo{}}
	auth, err := checkedAuth(req.AuthID, req.AuthProvider, req.StorageJSON, req.Metadata)
	if err != nil {
		return result, err
	}
	stored, metadata, _, err := credentialFromJSON(auth.StorageJSON)
	if err != nil {
		return result, err
	}
	maps.Copy(metadata, auth.Metadata)
	chosen, err := credentialSite(stored)
	if err != nil {
		return result, err
	}
	renewAttempted := false
	if allowRenew && shouldProactivelyRenew(stored) {
		renewAttempted = true
		if resp, handled, renewErr := s.tryRenewDiscovery(ctx, req, call, auth, chosen, stored, metadata, stored.ExpiresAt.IsZero() || !time.Now().Before(stored.ExpiresAt)); handled {
			return resp, renewErr
		}
	}
	headers, err := auth.RequestHeaders()
	if err != nil {
		return result, err
	}
	var config json.RawMessage
	err = request(ctx, chosen, req.HostCallbackID, call, "GET", "/v3/config", headers, nil, &config)
	if ctx.Err() != nil {
		return result, failure("model_discovery_cancelled", "model discovery was cancelled", 408)
	}
	if err != nil && allowRenew && !renewAttempted && canAttemptRenew(stored) {
		if upstream, ok := errors.AsType[*upstreamError](err); ok && upstream.status == 401 {
			if resp, handled, renewErr := s.tryRenewDiscovery(ctx, req, call, auth, chosen, stored, metadata, true); handled {
				return resp, renewErr
			}
		}
	}
	var models []CatalogModel
	if err == nil {
		models, err = parseModelConfig(chosen.id, config, time.Now(), false)
	}
	status, reason := "success", "success"
	changed := false
	if err == nil {
		nextSnapshot := newModelSnapshot(stored.ModelSnapshot, req.AuthID, chosen.id, models, time.Now().UTC(), s.Config())
		var prevModels []CatalogModel
		var prevHistory *modelFreeHistory
		if stored.ModelSnapshot != nil {
			prevModels = stored.ModelSnapshot.Models
			prevHistory = stored.ModelSnapshot.FreeHistory
		}
		changed = stored.ModelDiscoveryFailure != "" || !validModelSnapshot(stored.ModelSnapshot, req.AuthID, chosen.id) ||
			!reflect.DeepEqual(prevModels, nextSnapshot.Models) || !reflect.DeepEqual(prevHistory, nextSnapshot.FreeHistory)
		if changed {
			stored.ModelSnapshot = nextSnapshot
			stored.ModelDiscoveryFailure = ""
		}
		if len(models) == 0 {
			status = "empty"
		}
		return s.finishDiscovery(ctx, req, call, chosen, stored, metadata, models, status, reason, changed)
	}
	return s.finishDiscoveryFailure(ctx, req, call, chosen, stored, metadata, discoveryReason(err))
}

func (s *Service) tryRenewDiscovery(ctx context.Context, req authModelRequest, call func(string, []byte) ([]byte, error), auth AuthData, chosen site, stored credential, metadata map[string]any, applyFailure bool) (ModelResponse, bool, error) {
	resp, renewErr := s.renewWithDiscovery(ctx, auth, req.HostCallbackID, call)
	if renewErr == nil {
		return resp, true, nil
	}
	if ctx.Err() != nil {
		return ModelResponse{Provider: provider, Models: []ModelInfo{}}, true, failure("model_discovery_cancelled", "model discovery was cancelled", 408)
	}
	if detail, ok := errors.AsType[*Error](renewErr); ok && detail.Code == "host_log_failed" {
		return ModelResponse{Provider: provider, Models: []ModelInfo{}}, true, renewErr
	}
	if applyFailure {
		if reason, handled := discoveryReasonFromRenewError(renewErr); handled {
			failureResp, failureErr := s.finishDiscoveryFailure(ctx, req, call, chosen, stored, metadata, reason)
			return failureResp, true, failureErr
		}
	}
	return ModelResponse{}, false, nil
}

func shouldProactivelyRenew(stored credential) bool {
	if stored.ExpiresAt.IsZero() || !canAttemptRenew(stored) {
		return false
	}
	return !time.Now().Add(refreshLead).Before(stored.ExpiresAt)
}

func discoveryReasonFromRenewError(err error) (string, bool) {
	detail, ok := errors.AsType[*Error](err)
	if !ok {
		return "", false
	}
	switch detail.Code {
	case "invalid_grant", "refresh_rejected", "refresh_expired":
		return "auth_rejected", true
	case "refresh_timeout", "refresh_rate_limited", "host_http_failed", "host_unavailable":
		return "temporary_failure", true
	case "refresh_failed":
		if detail.HTTPStatus >= 500 || detail.HTTPStatus == 429 || detail.HTTPStatus == 504 {
			return "temporary_failure", true
		}
	}
	return "", false
}

func (s *Service) finishDiscoveryFailure(ctx context.Context, req authModelRequest, call func(string, []byte) ([]byte, error), chosen site, stored credential, metadata map[string]any, reason string) (ModelResponse, error) {
	var models []CatalogModel
	status := "unavailable"
	changed := false
	if reason == "auth_rejected" || reason == "missing_cli_config" || reason == "invalid_model_config" {
		changed = stored.ModelDiscoveryFailure != reason
		stored.ModelDiscoveryFailure = reason
	} else if reason == "temporary_failure" && stored.ModelDiscoveryFailure == "" && validModelSnapshot(stored.ModelSnapshot, req.AuthID, chosen.id) {
		models = stored.ModelSnapshot.Models
		status = "snapshot"
	}
	return s.finishDiscovery(ctx, req, call, chosen, stored, metadata, models, status, reason, changed)
}

func (s *Service) finishDiscovery(ctx context.Context, req authModelRequest, call func(string, []byte) ([]byte, error), chosen site, stored credential, metadata map[string]any, models []CatalogModel, status, reason string, changed bool) (ModelResponse, error) {
	result := ModelResponse{Provider: provider, Models: []ModelInfo{}}
	prefix := ""
	if s.modelPrefixEnabled(chosen.id) {
		prefix = chosen.modelPrefix
	}
	exposedModels := models
	if s.excludeAutoModelsEnabled() {
		exposedModels = filterCatalogModels(chosen.id, exposedModels)
	}
	if s.smartModelAggregationEnabled() {
		exposedModels = aggregateCatalogModels(exposedModels)
	}
	if status == "success" && len(exposedModels) == 0 {
		status = "empty"
	}
	for _, model := range exposedModels {
		info := ModelInfo{
			ID: prefix + model.ID, Object: "model", OwnedBy: provider, Type: provider,
			DisplayName: model.Name, Name: model.ID, ContextLength: model.ContextLength,
			InputTokenLimit: model.ContextLength, OutputTokenLimit: model.MaxOutputTokens, MaxCompletionTokens: model.MaxOutputTokens,
			SupportedInputModalities: []string{"text"}, SupportedOutputModalities: []string{"text"},
		}
		if catalogImages(chosen.id, model.ID, model.Images) {
			info.SupportedInputModalities = append(info.SupportedInputModalities, "image")
		}
		if len(model.Efforts) > 0 {
			info.Thinking = &ThinkingSupport{ZeroAllowed: slices.Contains(model.Efforts, "none"), Levels: model.Efforts}
		}
		result.Models = append(result.Models, info)
	}
	if changed {
		var err error
		result.AuthUpdate, err = authFromCredential(stored, metadata)
		if err != nil {
			return result, err
		}
	}
	fields := map[string]any{"site": chosen.id, "auth_id": req.AuthID, "status": status, "reason": reason, "model_count": len(result.Models)}
	if status == "snapshot" {
		fields["snapshot_at"] = stored.ModelSnapshot.CapturedAt.Format(time.RFC3339Nano)
	}
	level := "info"
	if reason != "success" {
		level = "warn"
	}
	logRequest, err := json.Marshal(struct {
		HostCallbackID string         `json:"host_callback_id"`
		Level          string         `json:"level"`
		Message        string         `json:"message"`
		Fields         map[string]any `json:"fields"`
	}{req.HostCallbackID, level, "WorkBuddy model discovery", fields})
	if err != nil {
		return result, failure("internal_error", "cannot encode model discovery diagnostic", 500)
	}
	if call == nil {
		return result, failure("host_unavailable", "host diagnostic callback is unavailable", 503)
	}
	reply, err := call("host.log", logRequest)
	var envelope struct {
		OK bool `json:"ok"`
	}
	if err != nil || json.Unmarshal(reply, &envelope) != nil || !envelope.OK {
		return result, failure("host_log_failed", "cannot report model discovery diagnostic", 502)
	}
	if ctx.Err() != nil {
		return result, failure("model_discovery_cancelled", "model discovery was cancelled", 408)
	}
	return result, nil
}

// captureModelSnapshot attaches the current account catalog before a credential
// lifecycle result reaches CPA's persistence boundary. Catalog failures must not
// discard credentials after a successful upstream token rotation.
func (s *Service) captureModelSnapshot(ctx context.Context, auth AuthData, callbackID string, call func(string, []byte) ([]byte, error)) AuthData {
	if ctx.Err() != nil {
		return auth
	}
	result, err := s.discoverModelsWithoutRenew(ctx, authModelRequest{
		AuthID: auth.ID, AuthProvider: auth.Provider, StorageJSON: auth.StorageJSON,
		Metadata: auth.Metadata, HostCallbackID: callbackID,
	}, call)
	if err != nil {
		code := "model_snapshot_unavailable"
		if detail, ok := err.(*Error); ok {
			code = detail.Code
		}
		log.Printf("WorkBuddy account %s retained its credentials after model snapshot failure (%s)", auth.ID, code)
	}
	if result.AuthUpdate.ID != "" {
		return result.AuthUpdate
	}
	return auth
}

func discoveryReason(err error) string {
	if upstream, ok := errors.AsType[*upstreamError](err); ok {
		if upstream.invalidToken {
			return "auth_rejected"
		}
		if upstream.status == 408 || upstream.status == 429 || upstream.status >= 500 {
			return "temporary_failure"
		}
		return "upstream_failure"
	}
	if detail, ok := errors.AsType[*Error](err); ok {
		switch detail.Code {
		case "missing_cli_config", "invalid_model_config":
			return detail.Code
		case "host_http_failed", "host_unavailable":
			return "temporary_failure"
		case "invalid_upstream":
			return "invalid_model_config"
		}
	}
	return "upstream_failure"
}

func validModelSnapshot(snapshot *modelSnapshot, authID, siteID string) bool {
	if snapshot == nil || snapshot.AuthID != authID || snapshot.Site != siteID || snapshot.CapturedAt.IsZero() || snapshot.CapturedAt.After(time.Now()) || snapshot.Models == nil {
		return false
	}
	seen := make(map[string]bool, len(snapshot.Models))
	for _, model := range snapshot.Models {
		if !catalogID(model.ID) || seen[model.ID] || model.ContextLength < 0 || model.MaxOutputTokens < 0 {
			return false
		}
		seen[model.ID] = true
	}
	return true
}
