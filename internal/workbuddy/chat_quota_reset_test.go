package workbuddy_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"cpa-workbuddy/internal/workbuddy"
)

// TestChatQuotaRefusalsCarryScopeAndReset verifies that model-scoped quota
// refusals surface the upstream reset deadline, so CPA can cool only the
// affected model and clients learn the real retry time instead of a
// misleading sub-second hint.
func TestChatQuotaRefusalsCarryScopeAndReset(t *testing.T) {
	now := time.Now()
	future := now.Add(90 * time.Minute).Truncate(time.Second).UTC()
	past := now.Add(-time.Hour).Truncate(time.Second).UTC()
	far := now.Add(10 * 24 * time.Hour).Truncate(time.Second).UTC()
	for _, tc := range []struct {
		name                           string
		status                         int
		body, header                   string
		wantCode, wantUpstream         string
		wantScoped, wantResetInMessage bool
		wantRetryMin, wantRetryMax     int64
	}{
		{
			name:               "6004-future-reset",
			status:             429,
			body:               `{"code":6004,"msg":"usage exceeds frequency limit, but don't worry, your usage will reset at ` + future.Format("2006-01-02 15:04:05") + ` UTC+8, alternatively, you can switch to the other models to continue using it.","requestId":"fixture-request","resetAt":` + strconv.FormatInt(future.Unix(), 10) + `}`,
			wantCode:           "transient_rate_limit",
			wantUpstream:       "6004",
			wantResetInMessage: true,
			wantRetryMin:       5390,
			wantRetryMax:       5400,
		},
		{
			name:               "6004-string-reset",
			status:             429,
			body:               `{"code":6004,"msg":"usage exceeds frequency limit","resetAt":"` + strconv.FormatInt(future.Unix(), 10) + `"}`,
			wantCode:           "transient_rate_limit",
			wantUpstream:       "6004",
			wantResetInMessage: true,
			wantRetryMin:       5390,
			wantRetryMax:       5400,
		},
		{
			name:               "6004-body-reset-overrides-header",
			status:             429,
			header:             "7",
			body:               `{"code":6004,"resetAt":` + strconv.FormatInt(future.Unix(), 10) + `}`,
			wantCode:           "transient_rate_limit",
			wantUpstream:       "6004",
			wantResetInMessage: true,
			wantRetryMin:       5390,
			wantRetryMax:       5400,
		},
		{
			name:               "6004-reset-inside-error-envelope",
			status:             429,
			body:               `{"error":{"code":6004,"resetAt":` + strconv.FormatInt(future.Unix(), 10) + `}}`,
			wantCode:           "transient_rate_limit",
			wantUpstream:       "6004",
			wantResetInMessage: true,
			wantRetryMin:       5390,
			wantRetryMax:       5400,
		},
		{
			name:         "6004-elapsed-reset",
			status:       429,
			body:         `{"code":6004,"msg":"usage exceeds frequency limit","resetAt":` + strconv.FormatInt(past.Unix(), 10) + `}`,
			wantCode:     "transient_rate_limit",
			wantUpstream: "6004",
			wantRetryMin: -1,
			wantRetryMax: -1,
		},
		{
			name:         "6004-untrustworthy-far-reset",
			status:       429,
			body:         `{"code":6004,"resetAt":` + strconv.FormatInt(far.Unix(), 10) + `}`,
			wantCode:     "transient_rate_limit",
			wantUpstream: "6004",
			wantRetryMin: -1,
			wantRetryMax: -1,
		},
		{
			name:         "6004-millisecond-reset-rejected",
			status:       429,
			body:         `{"code":6004,"resetAt":` + strconv.FormatInt(future.UnixMilli(), 10) + `}`,
			wantCode:     "transient_rate_limit",
			wantUpstream: "6004",
			wantRetryMin: -1,
			wantRetryMax: -1,
		},
		{
			name:         "6004-without-reset-keeps-header-hint",
			status:       429,
			header:       "7",
			body:         `{"code":6004,"msg":"usage exceeds frequency limit"}`,
			wantCode:     "transient_rate_limit",
			wantUpstream: "6004",
			wantRetryMin: 7,
			wantRetryMax: 7,
		},
		{
			name:         "14003-saturated-model",
			status:       429,
			body:         `{"code":14003,"msg":"too many requests","requestId":"fixture","displayMsg":{"en":"Model busy. Please switch models or retry later"},"actions":["SWITCH_MODEL","RETRY"]}`,
			wantCode:     "transient_rate_limit",
			wantUpstream: "14003",
			wantRetryMin: -1,
			wantRetryMax: -1,
		},
		{
			name:         "14018-credits-are-credential-scoped",
			status:       429,
			body:         `{"code":14018,"msg":"credits exhausted"}`,
			wantCode:     "credit_package_exhausted",
			wantUpstream: "14018",
			wantScoped:   true,
			wantRetryMin: -1,
			wantRetryMax: -1,
		},
		{
			name:         "other-429-keeps-header-hint",
			status:       429,
			header:       "33",
			body:         `{"error":{"message":"private throttle"}}`,
			wantCode:     "rate_limit_exceeded",
			wantRetryMin: 33,
			wantRetryMax: 33,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			headers := map[string][]string{}
			if tc.header != "" {
				headers["Retry-After"] = []string{tc.header}
			}
			_, err := invoke(s, context.Background(), "executor.execute", chatWireRequest(parsedIdentity(t, "workbuddy", ""), false), func(method string, _ []byte) ([]byte, error) {
				switch method {
				case "host.http.do_stream":
					return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"status_code": tc.status, "headers": headers, "stream_id": "quota-refusal"}})
				case "host.http.stream_read":
					return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"payload": []byte(tc.body), "done": true}})
				case "host.http.stream_close":
					return []byte(`{"ok":true,"result":{}}`), nil
				default:
					return nil, errors.New("unexpected quota refusal callback")
				}
			})
			detail, ok := errors.AsType[*workbuddy.Error](err)
			if !ok || detail.Code != tc.wantCode || detail.HTTPStatus != tc.status || detail.UpstreamCode != tc.wantUpstream {
				t.Fatalf("fault=%+v", detail)
			}
			if detail.CredentialScoped != tc.wantScoped {
				t.Fatalf("credential scoped=%v, want %v", detail.CredentialScoped, tc.wantScoped)
			}
			if tc.wantResetInMessage {
				expected := "; usage resets at " + future.Format(time.RFC3339)
				if !strings.Contains(detail.Message, expected) || !strings.HasSuffix(strings.Split(detail.Message, " (upstream")[0], expected) {
					t.Fatalf("message %q missing reset deadline %q", detail.Message, expected)
				}
			} else if strings.Contains(detail.Message, "resets at") {
				t.Fatalf("message %q must not claim a reset deadline", detail.Message)
			}
			if tc.wantRetryMin < 0 {
				if detail.RetryAfter != "" {
					t.Fatalf("retry=%q, want none", detail.RetryAfter)
				}
				return
			}
			seconds, parseErr := strconv.ParseInt(detail.RetryAfter, 10, 64)
			if parseErr != nil || seconds < tc.wantRetryMin || seconds > tc.wantRetryMax {
				t.Fatalf("retry=%q want [%d,%d]", detail.RetryAfter, tc.wantRetryMin, tc.wantRetryMax)
			}
		})
	}
}
