package workbuddy_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"cpa-workbuddy/internal/workbuddy"
)

func freeFallbackTestModels() []map[string]any {
	return []map[string]any{
		{"id": "deepseek-v4.1-flash", "name": "Deepseek-V4.1-Flash", "credit_rate": 0, "free": true},
		{"id": "deepseek-v4.1-flash-sg", "name": "Deepseek-V4.1-Flash", "credit_rate": 0.03, "free": false},
	}
}

func upstreamChatModel(t *testing.T, headers map[string][]string, body []byte) string {
	t.Helper()
	raw := body
	if strings.EqualFold(strings.Join(headers["Content-Encoding"], ""), "gzip") {
		reader, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("upstream body is not gzip: %v", err)
		}
		raw, err = io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		if err := reader.Close(); err != nil {
			t.Fatal(err)
		}
	}
	var parsed struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("upstream body is not JSON: %v", err)
	}
	return parsed.Model
}

// freeFallbackHostCall records the upstream chat model for every attempt and
// delegates host auth callbacks to the fake harness.
func freeFallbackHostCall(t *testing.T, h *fakeHostHarness, respond func(model string) (int, string)) (hostCall, *[]string) {
	t.Helper()
	var models []string
	type opened struct {
		status int
		body   []byte
	}
	pending := map[string]opened{}
	next := 0
	call := func(method string, raw []byte) ([]byte, error) {
		switch method {
		case "host.http.do_stream":
			var req struct {
				Method  string              `json:"method"`
				URL     string              `json:"url"`
				Headers map[string][]string `json:"headers"`
				Body    []byte              `json:"body"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, err
			}
			model := upstreamChatModel(t, req.Headers, req.Body)
			models = append(models, model)
			status, body := respond(model)
			next++
			id := "fallback-upstream-" + strconv.Itoa(next)
			pending[id] = opened{status: status, body: []byte(body)}
			return json.Marshal(map[string]any{"ok": true, "result": map[string]any{
				"status_code": status, "headers": map[string][]string{"Content-Type": {"text/event-stream"}}, "stream_id": id,
			}})
		case "host.http.stream_read":
			var ref struct {
				StreamID string `json:"stream_id"`
			}
			if err := json.Unmarshal(raw, &ref); err != nil {
				return nil, err
			}
			entry, ok := pending[ref.StreamID]
			if !ok {
				return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"done": true}})
			}
			delete(pending, ref.StreamID)
			payload := entry.body
			if entry.status == 200 {
				payload = []byte("data: {\"id\":\"chat-text\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"upstream\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}
			return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"payload": payload, "done": true}})
		case "host.http.stream_close":
			return []byte(`{"ok":true,"result":{}}`), nil
		default:
			return h.call(method, raw)
		}
	}
	return call, &models
}

// TestFreeQuotaFallbackAcrossAccounts verifies the single exposed model name
// behavior: free variants are preferred, an exhausted account only uses paid
// when every account's free quota is exhausted, the last exhausting request
// retries on the same account's paid variant, and a recovered free window
// switches back immediately.
func TestFreeQuotaFallbackAcrossAccounts(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("smart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	authA := guardTestAuth(t, "workbuddy-ai", "free-a", freeFallbackTestModels())
	authB := guardTestAuth(t, "workbuddy-ai", "free-b", freeFallbackTestModels())
	h := newFakeHostHarness(t, []workbuddy.AuthData{authA, authB})

	now := time.Now()
	resetA := now.Add(2 * time.Second).Truncate(time.Second)
	resetB := now.Add(2 * time.Hour).Truncate(time.Second)
	freeRefusals := 0
	respond := func(model string) (int, string) {
		if model != "deepseek-v4.1-flash" {
			return 200, ""
		}
		freeRefusals++
		if freeRefusals > 2 {
			return 200, ""
		}
		reset := resetA
		if freeRefusals > 1 {
			reset = resetB
		}
		return 429, `{"code":6004,"msg":"usage exceeds frequency limit","resetAt":` + strconv.FormatInt(reset.Unix(), 10) + `}`
	}
	call, models := freeFallbackHostCall(t, h, respond)
	execute := func(auth workbuddy.AuthData) error {
		_, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(auth, "wb-ai/deepseek-v4.1-flash", guardChatPayload()), call)
		return err
	}

	// 1. Account A's free quota is exhausted while B still has free quota: the
	// request fails with a model-scoped 429 and never touches paid.
	err := execute(authA)
	var detail *workbuddy.Error
	if !errors.As(err, &detail) || detail.Code != "transient_rate_limit" || detail.UpstreamCode != "6004" || detail.HTTPStatus != 429 || detail.CredentialScoped {
		t.Fatalf("first account exhaustion error = %+v", err)
	}
	if len(*models) != 1 || (*models)[0] != "deepseek-v4.1-flash" {
		t.Fatalf("first account upstream models = %v, want only free", *models)
	}

	// 2. Account B exhausts the last free window: the same request retries with
	// B's paid variant and succeeds.
	if err := execute(authB); err != nil {
		t.Fatalf("last free window exhaustion did not fall back to paid: %v", err)
	}
	if len(*models) != 3 || (*models)[1] != "deepseek-v4.1-flash" || (*models)[2] != "deepseek-v4.1-flash-sg" {
		t.Fatalf("last account upstream models = %v, want free then paid retry", *models)
	}

	// 3. With every free window exhausted, both accounts route directly to paid.
	if err := execute(authA); err != nil {
		t.Fatalf("paid fallback on account A failed: %v", err)
	}
	if (*models)[len(*models)-1] != "deepseek-v4.1-flash-sg" {
		t.Fatalf("account A did not use paid variant: %v", *models)
	}
	if err := execute(authB); err != nil {
		t.Fatalf("paid fallback on account B failed: %v", err)
	}
	if (*models)[len(*models)-1] != "deepseek-v4.1-flash-sg" {
		t.Fatalf("account B did not use paid variant: %v", *models)
	}

	// 4. Once A's free usage window reopens it switches back to free at once,
	// while B (still exhausted) is rejected with a 429 instead of using paid.
	if wait := time.Until(resetA.Add(150 * time.Millisecond)); wait > 0 {
		time.Sleep(wait)
	}
	before := len(*models)
	if err := execute(authA); err != nil {
		t.Fatalf("recovered account A did not use free again: %v", err)
	}
	if len(*models) != before+1 || (*models)[before] != "deepseek-v4.1-flash" {
		t.Fatalf("recovered account A upstream models = %v, want free", *models)
	}
	err = execute(authB)
	if !errors.As(err, &detail) || detail.Code != "transient_rate_limit" || detail.UpstreamCode != "6004" {
		t.Fatalf("still exhausted account B error = %+v, want free-quota 429", err)
	}
	if len(*models) != before+1 {
		t.Fatalf("still exhausted account B reached upstream: %v", *models)
	}
}

func TestFreeQuotaFallbackNotBlockedByPaidAfterFreeGuard(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	if err := s.Reconfigure([]byte("block_paid_after_free: true\nsmart_model_aggregation: true\n")); err != nil {
		t.Fatal(err)
	}
	auth := parsedIdentity(t, "workbuddy-ai", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	catalog := `{"agents":[{"name":"cli","models":["deepseek-v4.1-flash","deepseek-v4.1-flash-sg"]}],"models":[{"id":"deepseek-v4.1-flash","name":"Deepseek-V4.1-Flash","credits":"x0.00"},{"id":"deepseek-v4.1-flash-sg","name":"Deepseek-V4.1-Flash","credits":"x0.03"}]}`
	setFreeGuardCatalog(h, &catalog)
	discovered := freeGuardDiscover(t, s, auth, h)
	if discovered.AuthUpdate.ID == "" || !strings.Contains(string(discovered.AuthUpdate.StorageJSON), `"free_history"`) {
		t.Fatalf("discovery did not record free history: %s", discovered.AuthUpdate.StorageJSON)
	}
	var updated map[string]any
	if err := json.Unmarshal(discovered.AuthUpdate.StorageJSON, &updated); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.authMap["workbuddy-ai-a"]["json"] = updated
	h.mu.Unlock()

	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	respond := func(model string) (int, string) {
		if model == "deepseek-v4.1-flash" {
			return 429, `{"code":6004,"msg":"usage exceeds frequency limit","resetAt":` + strconv.FormatInt(resetAt.Unix(), 10) + `}`
		}
		return 200, ""
	}
	call, models := freeFallbackHostCall(t, h, respond)
	if _, err := invoke(s, context.Background(), "executor.execute", requestProtocolInput(discovered.AuthUpdate, "wb-ai/deepseek-v4.1-flash", guardChatPayload()), call); err != nil {
		t.Fatalf("free-quota paid fallback was blocked by the paid-after-free guard: %v", err)
	}
	if len(*models) != 2 || (*models)[0] != "deepseek-v4.1-flash" || (*models)[1] != "deepseek-v4.1-flash-sg" {
		t.Fatalf("upstream models = %v, want free then paid retry", *models)
	}
}

func TestAggregatedCatalogExposesSingleModelName(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	auth := parsedIdentity(t, "workbuddy-ai", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	catalog := `{"agents":[{"name":"cli","models":["deepseek-v4.1-flash","deepseek-v4.1-flash-sg","deepseek-v4.1-flash-paid"]}],"models":[{"id":"deepseek-v4.1-flash","name":"Deepseek-V4.1-Flash","credits":"x0.00"},{"id":"deepseek-v4.1-flash-sg","name":"Deepseek-V4.1-Flash","credits":"x0.03"},{"id":"deepseek-v4.1-flash-paid","name":"Deepseek-V4.1-Flash","credits":"x0.05"}]}`
	setFreeGuardCatalog(h, &catalog)
	resp := freeGuardDiscover(t, s, auth, h)
	if len(resp.Models) != 1 || resp.Models[0].ID != "wb-ai/deepseek-v4.1-flash" {
		ids := make([]string, 0, len(resp.Models))
		for _, model := range resp.Models {
			ids = append(ids, model.ID)
		}
		t.Fatalf("exposed models = %v, want single wb-ai/deepseek-v4.1-flash", ids)
	}
}
