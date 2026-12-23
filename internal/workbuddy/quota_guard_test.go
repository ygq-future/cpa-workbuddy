package workbuddy_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"cpa-workbuddy/internal/workbuddy"
)

func guardTestAuth(t *testing.T, site, uid string, models []map[string]any) workbuddy.AuthData {
	t.Helper()
	s := workbuddy.New()
	defer s.Close()
	parse := func(raw []byte) workbuddy.AuthData {
		result, err := invoke(s, context.Background(), "auth.parse", map[string]any{"Provider": "workbuddy", "RawJSON": raw}, nil)
		if err != nil {
			t.Fatal(err)
		}
		parsed := result.(workbuddy.ParseResponse)
		if !parsed.Handled {
			t.Fatal("browser credential was not recognized")
		}
		return parsed.Auth
	}
	base := map[string]any{
		"provider": "workbuddy", "type": "workbuddy", "credential_type": "browser", "version": 1,
		"site": site, "uid": uid, "display_name": "Guard " + uid,
		"access_token": "fixture-browser-access", "expires_at": "2030-01-01T00:00:00Z",
	}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	first := parse(raw)
	base["model_snapshot"] = map[string]any{
		"auth_id": first.ID, "site": site, "captured_at": time.Now().UTC().Format(time.RFC3339),
		"models": models,
	}
	raw, err = json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	return parse(raw)
}

func guardTestModels() []map[string]any {
	return []map[string]any{
		{"id": "paid-model", "name": "Paid Model", "credit_rate": 2, "free": false},
		{"id": "free-model", "name": "Free Model", "credit_rate": 0, "free": true},
		{"id": "unknown-model", "name": "Unknown Pricing"},
		{"id": "shared", "name": "Shared Paid", "credit_rate": 3, "free": false},
		{"id": "shared-free", "name": "Shared Free", "credit_rate": 0, "free": true},
	}
}

func guardQuotaHandler(remaining float64) func(method, reqURL string, body []byte) (int, []byte) {
	used := 10 - remaining
	summary := fmt.Sprintf(`{"code":0,"data":{"IsPaidUser":true,"SubscriptionPackageName":"Pro","CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"10","CycleUsedCapacity":"%g","CycleRemainCapacity":"%g"}]}}`, used, remaining)
	return func(method, reqURL string, body []byte) (int, []byte) {
		switch {
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-summary"):
			return 200, []byte(summary)
		case strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-paid-packages"),
			strings.HasSuffix(reqURL, "/billing/meter/get-user-resource-free-packages"):
			return 200, []byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
		default:
			return 404, []byte(`{}`)
		}
	}
}

func guardExecuteCall(h *fakeHostHarness, upstream *int) hostCall {
	read := false
	return func(method string, raw []byte) ([]byte, error) {
		switch method {
		case "host.http.do_stream":
			*upstream++
			read = false
			return json.Marshal(map[string]any{"ok": true, "result": map[string]any{
				"status_code": 200, "headers": map[string][]string{"Content-Type": {"text/event-stream"}}, "stream_id": "guard-upstream",
			}})
		case "host.http.stream_read":
			if read {
				return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"done": true}})
			}
			read = true
			payload := []byte("data: {\"id\":\"chat-text\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"paid-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"payload": payload, "done": false}})
		case "host.http.stream_close":
			return []byte(`{"ok":true,"result":{}}`), nil
		default:
			return h.call(method, raw)
		}
	}
}

func countQuotaSummaries(h *fakeHostHarness) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	count := 0
	for _, req := range h.requests {
		if strings.HasSuffix(req.URL, "/billing/meter/get-user-resource-summary") {
			count++
		}
	}
	return count
}

func guardChatPayload() []byte {
	return []byte(`{"messages":[{"role":"user","content":"hi"}]}`)
}

func TestQuotaGuardBlocksLowCreditPaidModelWithModelScoped429(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("min_credit_threshold: 5\nquota_guard_ttl_seconds: 300\n")); err != nil {
		t.Fatal(err)
	}
	auth := guardTestAuth(t, "workbuddy", "low", guardTestModels())
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	h.handler = guardQuotaHandler(2)
	upstream := 0
	call := guardExecuteCall(h, &upstream)
	req := requestProtocolInput(auth, "wb/paid-model", guardChatPayload())

	for attempt := range 2 {
		_, err := invoke(s, context.Background(), "executor.execute", req, call)
		detail, ok := errors.AsType[*workbuddy.Error](err)
		if !ok || detail.Code != "credit_below_threshold" || detail.HTTPStatus != 429 || detail.RetryAfter != "60" || detail.CredentialScoped {
			t.Fatalf("attempt %d: guard error=%+v", attempt, detail)
		}
		if !strings.Contains(detail.Message, "below the configured minimum 5") || !strings.Contains(detail.Message, "credits 2 are") {
			t.Fatalf("attempt %d: guard message=%q", attempt, detail.Message)
		}
	}
	if upstream != 0 {
		t.Fatalf("guard forwarded %d upstream requests", upstream)
	}
	if got := countQuotaSummaries(h); got != 1 {
		t.Fatalf("quota refreshes = %d, want 1 within TTL", got)
	}
}

func TestQuotaGuardAllowsFreeModelsAndFreeVariantRouting(t *testing.T) {
	for _, model := range []string{"wb/free-model", "wb/shared"} {
		t.Run(model, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			if err := s.Reconfigure([]byte("min_credit_threshold: 5\nquota_guard_ttl_seconds: 300\n")); err != nil {
				t.Fatal(err)
			}
			auth := guardTestAuth(t, "workbuddy", "free-user", guardTestModels())
			h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
			h.handler = func(method, reqURL string, body []byte) (int, []byte) {
				t.Fatalf("free model requested quota endpoint %s", reqURL)
				return 500, nil
			}
			upstream := 0
			_, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(auth, model, guardChatPayload()), guardExecuteCall(h, &upstream))
			if err != nil {
				t.Fatalf("free model execute failed: %v", err)
			}
			if upstream != 1 {
				t.Fatalf("free model upstream requests = %d, want 1", upstream)
			}
			if got := countQuotaSummaries(h); got != 0 {
				t.Fatalf("free model triggered %d quota refreshes", got)
			}
		})
	}
}

func TestQuotaGuardIsPerAccountAndDisabledAtZero(t *testing.T) {
	authLow := guardTestAuth(t, "workbuddy", "account-low", guardTestModels())
	authHigh := guardTestAuth(t, "workbuddy", "account-high", guardTestModels())
	if authLow.ID == authHigh.ID {
		t.Fatal("test accounts must have distinct credential IDs")
	}

	// Low account is blocked; another account with sufficient credits is allowed.
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("min_credit_threshold: 5\nquota_guard_ttl_seconds: 300\n")); err != nil {
		t.Fatal(err)
	}
	lowHost := newFakeHostHarness(t, []workbuddy.AuthData{authLow})
	lowHost.handler = guardQuotaHandler(2)
	lowUpstream := 0
	_, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(authLow, "wb/paid-model", guardChatPayload()), guardExecuteCall(lowHost, &lowUpstream))
	if detail, ok := errors.AsType[*workbuddy.Error](err); !ok || detail.Code != "credit_below_threshold" {
		t.Fatalf("low account guard error=%+v", err)
	}

	highHost := newFakeHostHarness(t, []workbuddy.AuthData{authHigh})
	highHost.handler = guardQuotaHandler(8)
	highUpstream := 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(authHigh, "wb/paid-model", guardChatPayload()), guardExecuteCall(highHost, &highUpstream)); err != nil {
		t.Fatalf("high account execute failed: %v", err)
	}
	if highUpstream != 1 {
		t.Fatalf("high account upstream requests = %d, want 1", highUpstream)
	}

	// Threshold 0 disables the guard entirely.
	disabled := workbuddy.New()
	defer disabled.Close()
	if err := disabled.Reconfigure([]byte("min_credit_threshold: 0\nquota_guard_ttl_seconds: 300\n")); err != nil {
		t.Fatal(err)
	}
	disabledHost := newFakeHostHarness(t, []workbuddy.AuthData{authLow})
	disabledHost.handler = func(method, reqURL string, body []byte) (int, []byte) {
		t.Fatalf("disabled guard requested quota endpoint %s", reqURL)
		return 500, nil
	}
	disabledUpstream := 0
	if _, err := invoke(disabled, context.Background(), "executor.execute", requestProtocolInput(authLow, "wb/paid-model", guardChatPayload()), guardExecuteCall(disabledHost, &disabledUpstream)); err != nil {
		t.Fatalf("disabled guard execute failed: %v", err)
	}
	if disabledUpstream != 1 {
		t.Fatalf("disabled guard upstream requests = %d, want 1", disabledUpstream)
	}
}

func TestQuotaGuardTreatsUnknownPricingAsCreditConsuming(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("min_credit_threshold: 5\nquota_guard_ttl_seconds: 300\n")); err != nil {
		t.Fatal(err)
	}
	auth := guardTestAuth(t, "workbuddy", "unknown-pricing", guardTestModels())
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	h.handler = guardQuotaHandler(2)
	upstream := 0
	_, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(auth, "wb/unknown-model", guardChatPayload()), guardExecuteCall(h, &upstream))
	detail, ok := errors.AsType[*workbuddy.Error](err)
	if !ok || detail.Code != "credit_below_threshold" || upstream != 0 {
		t.Fatalf("unknown pricing error=%+v upstream=%d", detail, upstream)
	}
}

func TestQuotaGuardFailOpenOnRefreshFailure(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("min_credit_threshold: 5\nquota_guard_ttl_seconds: 300\n")); err != nil {
		t.Fatal(err)
	}
	auth := guardTestAuth(t, "workbuddy", "refresh-failure", guardTestModels())
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		return 500, []byte(`{"code":500,"msg":"billing unavailable"}`)
	}
	upstream := 0
	call := guardExecuteCall(h, &upstream)
	for attempt := range 2 {
		if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(auth, "wb/paid-model", guardChatPayload()), call); err != nil {
			t.Fatalf("attempt %d: fail-open expected, got %v", attempt, err)
		}
	}
	if upstream != 2 {
		t.Fatalf("upstream requests = %d, want 2", upstream)
	}
	if got := countQuotaSummaries(h); got != 1 {
		t.Fatalf("billing refresh attempts = %d, want 1 during failure quiet window", got)
	}
}

func TestQuotaGuardSharesCachedQuotaWithPanelRefresh(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("min_credit_threshold: 5\nquota_guard_ttl_seconds: 300\n")); err != nil {
		t.Fatal(err)
	}
	auth := guardTestAuth(t, "workbuddy", "shared-cache", guardTestModels())
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	h.handler = guardQuotaHandler(8)
	quotaReq, _ := json.Marshal(map[string]any{
		"auth_index": "workbuddy-a", "auth_id": auth.ID, "provider": "workbuddy", "host_callback_id": "guard-quota",
	})
	if _, err := s.Handle(context.Background(), "quota.fetch", quotaReq, h.call); err != nil {
		t.Fatalf("quota.fetch failed: %v", err)
	}
	before := countQuotaSummaries(h)
	h.handler = func(method, reqURL string, body []byte) (int, []byte) {
		t.Fatalf("fresh cached quota should skip refresh, requested %s", reqURL)
		return 500, nil
	}
	upstream := 0
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(auth, "wb/paid-model", guardChatPayload()), guardExecuteCall(h, &upstream)); err != nil {
		t.Fatalf("cached quota execute failed: %v", err)
	}
	if upstream != 1 {
		t.Fatalf("upstream requests = %d, want 1", upstream)
	}
	if after := countQuotaSummaries(h); after != before {
		t.Fatalf("quota summaries changed from %d to %d", before, after)
	}
}

func TestQuotaGuardConfigValidation(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	for _, invalid := range []string{
		"min_credit_threshold: -1\n",
		"quota_guard_ttl_seconds: 9\n",
		"quota_guard_ttl_seconds: 90000\n",
	} {
		if err := s.Reconfigure([]byte(invalid)); err == nil {
			t.Fatalf("expected invalid config to fail: %q", invalid)
		}
	}
	if err := s.Reconfigure([]byte("min_credit_threshold: 12.5\nquota_guard_ttl_seconds: 60\n")); err != nil {
		t.Fatal(err)
	}
	cfg := s.Config()
	if cfg.MinCreditThreshold != 12.5 || cfg.QuotaGuardTTLSeconds != 60 {
		t.Fatalf("unexpected guard config: %+v", cfg)
	}
	fields := workbuddy.ConfigFields()
	names := make(map[string]bool)
	for _, field := range fields {
		names[field.Name] = true
	}
	if !names["min_credit_threshold"] || !names["quota_guard_ttl_seconds"] {
		t.Fatalf("ConfigFields missing quota guard fields: %+v", fields)
	}
}
