package workbuddy_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"cpa-workbuddy/internal/workbuddy"
)

const freeGuardCatalogFreeVariant = `{"agents":[{"name":"cli","models":["hy4flash-free"]}],"models":[{"id":"hy4flash-free","name":"HY4 Flash","credits":"x0.00"}]}`
const freeGuardCatalogPaidOnly = `{"agents":[{"name":"cli","models":["hy4flash-sg"]}],"models":[{"id":"hy4flash-sg","name":"HY4 Flash","credits":"x1.20"}]}`
const freeGuardCatalogBoth = `{"agents":[{"name":"cli","models":["hy4flash-free","hy4flash-sg"]}],"models":[{"id":"hy4flash-free","name":"HY4 Flash","credits":"x0.00"},{"id":"hy4flash-sg","name":"HY4 Flash","credits":"x1.20"}]}`
const freeGuardCatalogDirectFree = `{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash","name":"HY4 Flash","credits":"x0.00"}]}`
const freeGuardCatalogDirectPaid = `{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash","name":"HY4 Flash","credits":"x1.20"}]}`

func setFreeGuardCatalog(h *fakeHostHarness, catalog *string) {
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		if strings.HasSuffix(reqURL, "/v3/config") {
			return 200, []byte(`{"code":0,"data":` + *catalog + `}`)
		}
		return 404, []byte(`{}`)
	}
}

func freeGuardDiscover(t *testing.T, s *workbuddy.Service, auth workbuddy.AuthData, h *fakeHostHarness) workbuddy.ModelResponse {
	t.Helper()
	out, err := invoke(s, context.Background(), "model.for_auth", map[string]any{
		"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
		"Metadata": auth.Metadata, "host_callback_id": "free-guard-discovery",
	}, h.call)
	if err != nil {
		t.Fatalf("model discovery failed: %v", err)
	}
	return out.(workbuddy.ModelResponse)
}

func freeGuardPanelRefresh(t *testing.T, s *workbuddy.Service, h *fakeHostHarness) workbuddy.AuthData {
	t.Helper()
	q := url.Values{"auth_index": {"workbuddy-a"}, "refresh": {"1"}}
	res, err := s.HandleManagement(context.Background(), "free-guard-panel", h.call, http.MethodGet, "/v0/management/plugins/cpa-workbuddy/models", q, nil, "0.2.1")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("model refresh failed: status=%d err=%v", res.StatusCode, err)
	}
	return freeGuardHostAuth(t, s, h, "workbuddy-a")
}

func freeGuardPanelModels(t *testing.T, s *workbuddy.Service, h *fakeHostHarness, refresh bool) workbuddy.AccountModelsResponse {
	t.Helper()
	q := url.Values{"auth_index": {"workbuddy-a"}}
	if refresh {
		q.Set("refresh", "1")
	}
	res, err := s.HandleManagement(context.Background(), "free-guard-panel", h.call, http.MethodGet, "/v0/management/plugins/cpa-workbuddy/models", q, nil, "0.2.1")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("model list failed: status=%d err=%v", res.StatusCode, err)
	}
	var out workbuddy.AccountModelsResponse
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatalf("invalid model list response: %v", err)
	}
	return out
}

func freeGuardDashboard(t *testing.T, s *workbuddy.Service, h *fakeHostHarness) workbuddy.DashboardResponse {
	t.Helper()
	res, err := s.HandleManagement(context.Background(), "free-guard-panel", h.call, http.MethodGet, "/v0/management/plugins/cpa-workbuddy/dashboard", nil, nil, "0.2.1")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("dashboard failed: status=%d err=%v", res.StatusCode, err)
	}
	var out workbuddy.DashboardResponse
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatalf("invalid dashboard response: %v", err)
	}
	return out
}

func freeGuardAllowPaid(t *testing.T, s *workbuddy.Service, h *fakeHostHarness, model string) workbuddy.ManagementResult {
	t.Helper()
	body, err := json.Marshal(map[string]any{"model": model})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.HandleManagement(context.Background(), "free-guard-panel", h.call, http.MethodPost, "/v0/management/plugins/cpa-workbuddy/models/allow-paid", nil, body, "0.2.1")
	if err != nil {
		t.Fatalf("allow-paid failed: %v", err)
	}
	return res
}

func freeGuardHostAuth(t *testing.T, s *workbuddy.Service, h *fakeHostHarness, authIndex string) workbuddy.AuthData {
	t.Helper()
	h.mu.Lock()
	raw, err := json.Marshal(h.authMap[authIndex]["json"])
	h.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	out, err := invoke(s, context.Background(), "auth.parse", map[string]any{"Provider": "workbuddy", "RawJSON": raw}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return out.(workbuddy.ParseResponse).Auth
}

func TestFreeModelGuardBlocksPaidAfterFreeAndRestores(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	auth := parsedIdentity(t, "workbuddy", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	catalog := freeGuardCatalogFreeVariant
	setFreeGuardCatalog(h, &catalog)

	first := freeGuardDiscover(t, s, auth, h)
	if first.AuthUpdate.ID == "" || !strings.Contains(string(first.AuthUpdate.StorageJSON), `"free_history"`) {
		t.Fatalf("free discovery did not record free history: %s", first.AuthUpdate.StorageJSON)
	}
	upstream := 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(first.AuthUpdate, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream)); err != nil {
		t.Fatalf("free model request failed: %v", err)
	}
	if upstream != 1 {
		t.Fatalf("free model upstream requests = %d, want 1", upstream)
	}

	catalog = freeGuardCatalogPaidOnly
	second := freeGuardDiscover(t, s, first.AuthUpdate, h)
	upstream = 0
	_, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(second.AuthUpdate, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream))
	detail, ok := errors.AsType[*workbuddy.Error](err)
	if !ok || detail.Code != "paid_model_blocked" || detail.HTTPStatus != http.StatusTooManyRequests || detail.RetryAfter != "60" || detail.CredentialScoped {
		t.Fatalf("paid-after-free error = %+v", err)
	}
	if !strings.Contains(detail.Message, "previously free") || upstream != 0 {
		t.Fatalf("paid-after-free message=%q upstream=%d", detail.Message, upstream)
	}

	// The persisted snapshot carries the history across a service restart.
	restarted := workbuddy.New()
	defer restarted.Close()
	if err := restarted.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	upstream = 0
	_, err = invoke(restarted, context.Background(), "executor.execute", requestProtocolInput(second.AuthUpdate, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream))
	if detail, ok := errors.AsType[*workbuddy.Error](err); !ok || detail.Code != "paid_model_blocked" || upstream != 0 {
		t.Fatalf("restarted guard did not block: %v upstream=%d", err, upstream)
	}

	catalog = freeGuardCatalogFreeVariant
	third := freeGuardDiscover(t, s, second.AuthUpdate, h)
	upstream = 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(third.AuthUpdate, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream)); err != nil {
		t.Fatalf("restored free model request failed: %v", err)
	}
	if upstream != 1 {
		t.Fatalf("restored free upstream requests = %d, want 1", upstream)
	}
}

func TestFreeModelGuardDisabledRecordsNothing(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("block_paid_after_free: false\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	auth := parsedIdentity(t, "workbuddy", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	catalog := freeGuardCatalogFreeVariant
	setFreeGuardCatalog(h, &catalog)

	refresh := func() workbuddy.AuthData {
		t.Helper()
		return freeGuardPanelRefresh(t, s, h)
	}

	freeAuth := refresh()
	if strings.Contains(string(freeAuth.StorageJSON), `"free_history"`) {
		t.Fatalf("disabled guard recorded free history: %s", freeAuth.StorageJSON)
	}
	catalog = freeGuardCatalogPaidOnly
	paidAuth := refresh()
	if strings.Contains(string(paidAuth.StorageJSON), `"free_history"`) {
		t.Fatalf("disabled guard recorded free history after paid refresh: %s", paidAuth.StorageJSON)
	}
	upstream := 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(paidAuth, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream)); err != nil {
		t.Fatalf("disabled guard blocked request: %v", err)
	}
	if upstream != 1 {
		t.Fatalf("disabled guard upstream requests = %d, want 1", upstream)
	}

	// Enabling after the disabled refresh starts from the current paid snapshot.
	if err := s.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	paidAfterEnable := refresh()
	if strings.Contains(string(paidAfterEnable.StorageJSON), `"free_history"`) {
		t.Fatalf("paid model was recorded as previously free after enabling: %s", paidAfterEnable.StorageJSON)
	}
	upstream = 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(paidAfterEnable, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream)); err != nil {
		t.Fatalf("enabling after paid refresh blocked request: %v", err)
	}
	if upstream != 1 {
		t.Fatalf("enabling after paid refresh upstream requests = %d, want 1", upstream)
	}
}

func TestFreeModelGuardBlocksSameIDRepricing(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	auth := parsedIdentity(t, "workbuddy", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	catalog := `{"agents":[{"name":"cli","models":["hy4flash-free"]}],"models":[{"id":"hy4flash-free","name":"HY4 Flash","credits":"x0.00"}]}`
	setFreeGuardCatalog(h, &catalog)
	first := freeGuardDiscover(t, s, auth, h)

	// Same model ID is repriced: explicit Free becomes false despite the ID suffix.
	catalog = `{"agents":[{"name":"cli","models":["hy4flash-free"]}],"models":[{"id":"hy4flash-free","name":"HY4 Flash","credits":"x1.20"}]}`
	second := freeGuardDiscover(t, s, first.AuthUpdate, h)
	upstream := 0
	_, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(second.AuthUpdate, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream))
	if detail, ok := errors.AsType[*workbuddy.Error](err); !ok || detail.Code != "paid_model_blocked" || upstream != 0 {
		t.Fatalf("same-ID repricing guard did not block: %v upstream=%d", err, upstream)
	}
}

func TestFreeModelGuardMarkerCanBeClearedAndRearms(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	auth := parsedIdentity(t, "workbuddy", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	catalog := freeGuardCatalogFreeVariant
	setFreeGuardCatalog(h, &catalog)

	freeGuardPanelRefresh(t, s, h)
	catalog = freeGuardCatalogPaidOnly
	paidAuth := freeGuardPanelRefresh(t, s, h)
	models := freeGuardPanelModels(t, s, h, false)
	if len(models.FreeBlockedModels) != 1 || models.FreeBlockedModels[0].Model != "hy4flash" ||
		len(models.FreeBlockedModels[0].RawIDs) != 1 || models.FreeBlockedModels[0].RawIDs[0] != "hy4flash-sg" {
		t.Fatalf("blocked models = %+v", models.FreeBlockedModels)
	}
	dashboard := freeGuardDashboard(t, s, h)
	if len(dashboard.FreeBlockedModels) != 1 || dashboard.FreeBlockedModels[0].Model != "hy4flash" {
		t.Fatalf("dashboard blocked models = %+v", dashboard.FreeBlockedModels)
	}
	upstream := 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(paidAuth, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream)); err == nil {
		t.Fatal("paid-after-free model was not blocked before clearing marker")
	}
	if upstream != 0 {
		t.Fatalf("blocked request reached upstream: %d", upstream)
	}

	if res := freeGuardAllowPaid(t, s, h, "hy4flash"); res.StatusCode != http.StatusOK {
		t.Fatalf("allow-paid status = %d body=%s", res.StatusCode, res.Body)
	}
	if models = freeGuardPanelModels(t, s, h, false); len(models.FreeBlockedModels) != 0 {
		t.Fatalf("blocked models after clear = %+v", models.FreeBlockedModels)
	}
	allowedAuth := freeGuardHostAuth(t, s, h, "workbuddy-a")
	upstream = 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(allowedAuth, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream)); err != nil {
		t.Fatalf("cleared model still blocked: %v", err)
	}
	if upstream != 1 {
		t.Fatalf("cleared model upstream requests = %d, want 1", upstream)
	}

	// The ignore marker survives restart and resets when the model becomes free again.
	restarted := workbuddy.New()
	defer restarted.Close()
	if err := restarted.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	upstream = 0
	if _, err := invoke(restarted, context.Background(), "executor.execute", requestProtocolInput(allowedAuth, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream)); err != nil {
		t.Fatalf("persisted clear marker was lost: %v", err)
	}
	if upstream != 1 {
		t.Fatalf("restarted cleared model upstream requests = %d, want 1", upstream)
	}

	catalog = freeGuardCatalogFreeVariant
	freeGuardPanelRefresh(t, s, h)
	catalog = freeGuardCatalogPaidOnly
	rearmed := freeGuardPanelRefresh(t, s, h)
	if models = freeGuardPanelModels(t, s, h, false); len(models.FreeBlockedModels) != 1 || models.FreeBlockedModels[0].Model != "hy4flash" {
		t.Fatalf("re-armed blocked models = %+v", models.FreeBlockedModels)
	}
	upstream = 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(rearmed, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream)); err == nil {
		t.Fatal("new downgrade transition was not blocked after re-arming")
	}
	if upstream != 0 {
		t.Fatalf("re-armed blocked request reached upstream: %d", upstream)
	}
}

func TestFreeModelGuardExactMarkerClearKeepsCanonicalBlocked(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	auth := parsedIdentity(t, "workbuddy", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	catalog := `{"agents":[{"name":"cli","models":["hy4flash-free","hy4flash-sg"]}],"models":[{"id":"hy4flash-free","name":"HY4 Flash","credits":"x0.00"},{"id":"hy4flash-sg","name":"HY4 Flash","credits":"x1.20"}]}`
	setFreeGuardCatalog(h, &catalog)
	freeGuardPanelRefresh(t, s, h)

	// Another variant stays free while hy4flash-free is repriced to paid.
	catalog = `{"agents":[{"name":"cli","models":["hy4flash-hk","hy4flash-free"]}],"models":[{"id":"hy4flash-hk","name":"HY4 Flash","credits":"x0.00"},{"id":"hy4flash-free","name":"HY4 Flash","credits":"x1.20"}]}`
	freeGuardPanelRefresh(t, s, h)
	models := freeGuardPanelModels(t, s, h, false)
	if len(models.FreeBlockedModels) != 1 || models.FreeBlockedModels[0].Model != "hy4flash-free" {
		t.Fatalf("exact blocked models = %+v", models.FreeBlockedModels)
	}
	if res := freeGuardAllowPaid(t, s, h, "hy4flash-free"); res.StatusCode != http.StatusOK {
		t.Fatalf("allow-paid exact status = %d body=%s", res.StatusCode, res.Body)
	}
	allowedAuth := freeGuardHostAuth(t, s, h, "workbuddy-a")
	upstream := 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(allowedAuth, "wb/hy4flash-free", guardChatPayload()), guardExecuteCall(h, &upstream)); err != nil {
		t.Fatalf("cleared exact variant still blocked: %v", err)
	}
	if upstream != 1 {
		t.Fatalf("cleared exact variant upstream requests = %d, want 1", upstream)
	}

	// Clearing the exact variant must not allow a later canonical downgrade.
	catalog = freeGuardCatalogPaidOnly
	canonicalAuth := freeGuardPanelRefresh(t, s, h)
	if models = freeGuardPanelModels(t, s, h, false); len(models.FreeBlockedModels) != 1 || models.FreeBlockedModels[0].Model != "hy4flash" {
		t.Fatalf("canonical blocked models after exact clear = %+v", models.FreeBlockedModels)
	}
	upstream = 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(canonicalAuth, "wb/hy4flash", guardChatPayload()), guardExecuteCall(h, &upstream)); err == nil {
		t.Fatal("canonical downgrade was allowed by exact-variant clear")
	}
	if upstream != 0 {
		t.Fatalf("canonical blocked request reached upstream: %d", upstream)
	}
}

func TestFreeModelGuardPreservesExplicitPaidAndAggregationOff(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	auth := parsedIdentity(t, "workbuddy", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	catalog := freeGuardCatalogBoth
	setFreeGuardCatalog(h, &catalog)
	first := freeGuardDiscover(t, s, auth, h)

	// Explicit paid suffix keeps existing free-priority semantics.
	upstream := 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(first.AuthUpdate, "wb/hy4flash-sg", guardChatPayload()), guardExecuteCall(h, &upstream)); err != nil {
		t.Fatalf("explicit paid variant request failed: %v", err)
	}
	if upstream != 1 {
		t.Fatalf("explicit paid variant upstream requests = %d, want 1", upstream)
	}

	// With aggregation off, exact model IDs track free state independently.
	off := workbuddy.New()
	defer off.Close()
	if err := off.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: false\n")); err != nil {
		t.Fatal(err)
	}
	offAuth := parsedIdentity(t, "workbuddy", "")
	offHost := newFakeHostHarness(t, []workbuddy.AuthData{offAuth})
	catalog = freeGuardCatalogDirectFree
	setFreeGuardCatalog(offHost, &catalog)
	freeDirect := freeGuardDiscover(t, off, offAuth, offHost)
	catalog = freeGuardCatalogDirectPaid
	paidDirect := freeGuardDiscover(t, off, freeDirect.AuthUpdate, offHost)
	upstream = 0
	_, err := invoke(off, context.Background(), "executor.execute", requestProtocolInput(paidDirect.AuthUpdate, "wb/hy4flash", guardChatPayload()), guardExecuteCall(offHost, &upstream))
	if detail, ok := errors.AsType[*workbuddy.Error](err); !ok || detail.Code != "paid_model_blocked" || upstream != 0 {
		t.Fatalf("aggregation-off guard did not block: %v upstream=%d", err, upstream)
	}
}
