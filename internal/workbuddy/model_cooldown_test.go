package workbuddy_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"cpa-workbuddy/internal/workbuddy"
)

// TestModelCooldownsSurfaceOnPanel verifies that a 6004 refusal with a reset
// deadline is recorded per account and model, then surfaced on the dashboard
// and account-models responses so the control panel can show the unlock time.
func TestModelCooldownsSurfaceOnPanel(t *testing.T) {
	auth := parsedIdentity(t, "workbuddy", "")
	resetAt := time.Now().Add(90 * time.Minute).Truncate(time.Second).UTC()
	body := `{"code":6004,"msg":"usage exceeds frequency limit","requestId":"fixture","resetAt":` + strconv.FormatInt(resetAt.Unix(), 10) + `}`

	call := func(method string, raw []byte) ([]byte, error) {
		switch method {
		case "host.auth.list":
			return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"files": []map[string]any{{
				"id": auth.ID, "provider": "workbuddy", "auth_index": "wb-idx-1", "name": "WorkBuddy AI · fixture", "label": "WorkBuddy AI · fixture",
				"status": "error", "status_message": "WorkBuddy usage frequency limit exceeded; usage resets at " + resetAt.Format(time.RFC3339) + " (upstream code 6004)",
				"unavailable": true,
			}}}})
		case "host.auth.get", "host.auth.get_runtime":
			return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"json": json.RawMessage(auth.StorageJSON)}})
		case "host.http.do_stream":
			return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"status_code": 429, "headers": map[string][]string{}, "stream_id": "quota-refusal"}})
		case "host.http.stream_read":
			return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"payload": []byte(body), "done": true}})
		case "host.http.stream_close":
			return []byte(`{"ok":true,"result":{}}`), nil
		case "host.http.do":
			return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"StatusCode": 200, "Headers": map[string][]string{}, "Body": []byte(`{"code":0,"data":{"agents":[{"name":"cli","models":[]}]}}`)}})
		default:
			return nil, errors.New("unexpected callback " + method)
		}
	}

	s := workbuddy.New()
	defer s.Close()
	if _, err := invoke(s, context.Background(), "executor.execute", chatWireRequest(auth, false), call); err == nil {
		t.Fatal("expected the 6004 refusal to fail execution")
	}

	dashRes, err := s.HandleManagement(context.Background(), "cb-dash", call, http.MethodGet, "/v0/management/plugins/cpa-workbuddy/dashboard", url.Values{}, nil, "0.2.4")
	if err != nil || dashRes.StatusCode != 200 {
		t.Fatalf("dashboard failed: status=%d err=%v", dashRes.StatusCode, err)
	}
	var dash workbuddy.DashboardResponse
	if err := json.Unmarshal(dashRes.Body, &dash); err != nil || len(dash.Accounts) != 1 {
		t.Fatalf("unexpected dashboard payload: %s err=%v", dashRes.Body, err)
	}
	cooldowns := dash.Accounts[0].ModelCooldowns
	if len(cooldowns) != 1 {
		t.Fatalf("expected one model cooldown, got %+v", cooldowns)
	}
	got := cooldowns[0]
	if got.Model != "wb/common" || got.Reason != "6004" {
		t.Fatalf("cooldown identity mismatch: %+v", got)
	}
	lower, upper := resetAt.Add(-15*time.Second), resetAt.Add(15*time.Second)
	if got.ResetAt.Before(lower) || got.ResetAt.After(upper) {
		t.Fatalf("cooldown reset %v outside [%v, %v]", got.ResetAt, lower, upper)
	}

	modelsRes, err := s.HandleManagement(context.Background(), "cb-models", call, http.MethodGet, "/v0/management/plugins/cpa-workbuddy/models", url.Values{"auth_index": {"wb-idx-1"}}, nil, "0.2.4")
	if err != nil || modelsRes.StatusCode != 200 {
		t.Fatalf("models failed: status=%d err=%v", modelsRes.StatusCode, err)
	}
	var models workbuddy.AccountModelsResponse
	if err := json.Unmarshal(modelsRes.Body, &models); err != nil {
		t.Fatalf("unexpected models payload: %s err=%v", modelsRes.Body, err)
	}
	if len(models.ModelCooldowns) != 1 || models.ModelCooldowns[0].Model != "wb/common" {
		t.Fatalf("models response lost the cooldown: %+v", models.ModelCooldowns)
	}
}

// TestModelCooldownsIgnoreDeadlinelessRefusals keeps the panel honest: model
// availability is only reported for 429 model-scoped rate-limit refusals that
// carry a trustworthy reset deadline within 24h, and expired windows disappear.
func TestModelCooldownsIgnoreDeadlinelessRefusals(t *testing.T) {
	now := time.Now()
	future := now.Add(90 * time.Minute).Truncate(time.Second).UTC()
	past := now.Add(-time.Hour).Truncate(time.Second).UTC()
	for _, tc := range []struct {
		name   string
		status int
		header string
		body   string
	}{
		{name: "saturated-model", status: 429, body: `{"code":14003,"msg":"too many requests"}`},
		{name: "credits", status: 429, body: `{"code":14018,"msg":"credits exhausted"}`},
		{name: "elapsed-reset", status: 429, body: `{"code":6004,"msg":"usage exceeds frequency limit","resetAt":` + strconv.FormatInt(past.Unix(), 10) + `}`},
		{name: "no-reset", status: 429, body: `{"code":6004,"msg":"usage exceeds frequency limit"}`},
		{name: "millisecond-reset", status: 429, body: `{"code":6004,"msg":"usage exceeds frequency limit","resetAt":` + strconv.FormatInt(future.UnixMilli(), 10) + `}`},
		{name: "header-only-huge-retry-after", status: 429, header: "99999999", body: `{"code":6004,"msg":"usage exceeds frequency limit"}`},
		{name: "account-restricted-with-retry-header", status: 429, header: "120", body: `{"code":11140,"msg":"account restricted"}`},
		{name: "non-429-with-retry-header", status: 503, header: "120", body: `{"error":{"message":"service unavailable"}}`},
		{name: "non-429-with-reset-body", status: 502, header: "120", body: `{"code":6004,"resetAt":` + strconv.FormatInt(future.Unix(), 10) + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := parsedIdentity(t, "workbuddy", "")
			headers := map[string][]string{}
			if tc.header != "" {
				headers["Retry-After"] = []string{tc.header}
			}
			call := func(method string, raw []byte) ([]byte, error) {
				switch method {
				case "host.auth.list":
					return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"files": []map[string]any{{"id": auth.ID, "provider": "workbuddy", "auth_index": "wb-idx-2", "name": "fixture", "label": "fixture"}}}})
				case "host.auth.get", "host.auth.get_runtime":
					return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"json": json.RawMessage(auth.StorageJSON)}})
				case "host.http.do_stream":
					return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"status_code": tc.status, "headers": headers, "stream_id": "quota-refusal"}})
				case "host.http.stream_read":
					return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"payload": []byte(tc.body), "done": true}})
				case "host.http.stream_close":
					return []byte(`{"ok":true,"result":{}}`), nil
				default:
					return nil, errors.New("unexpected callback " + method)
				}
			}
			s := workbuddy.New()
			defer s.Close()
			if _, err := invoke(s, context.Background(), "executor.execute", chatWireRequest(auth, false), call); err == nil {
				t.Fatal("expected the refusal to fail execution")
			}
			dashRes, err := s.HandleManagement(context.Background(), "cb-dash", call, http.MethodGet, "/v0/management/plugins/cpa-workbuddy/dashboard", url.Values{}, nil, "0.2.4")
			if err != nil || dashRes.StatusCode != 200 {
				t.Fatalf("dashboard failed: status=%d err=%v", dashRes.StatusCode, err)
			}
			var dash workbuddy.DashboardResponse
			if err := json.Unmarshal(dashRes.Body, &dash); err != nil || len(dash.Accounts) != 1 {
				t.Fatalf("unexpected dashboard payload: %s err=%v", dashRes.Body, err)
			}
			if cooldowns := dash.Accounts[0].ModelCooldowns; len(cooldowns) != 0 {
				t.Fatalf("expected no model cooldowns, got %+v", cooldowns)
			}
		})
	}
}
