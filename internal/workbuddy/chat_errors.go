package workbuddy

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	chatErrorLimit = 64 << 10

	// chatQuotaResetLimit caps body-derived cooldown hints at one day so a
	// corrupt upstream resetAt value cannot park a model for weeks.
	chatQuotaResetLimit = 24 * time.Hour
)

type upstreamFailure struct {
	codes   []string
	resetAt int64
}

func readUpstreamFailure(body []byte) upstreamFailure {
	var result upstreamFailure
	var visit func(json.RawMessage, int)
	visit = func(raw json.RawMessage, depth int) {
		if depth > 8 {
			return
		}
		var value map[string]json.RawMessage
		if json.Unmarshal(raw, &value) != nil || value == nil {
			var text string
			if json.Unmarshal(raw, &text) == nil {
				if code, _, ok := strings.Cut(text, ":"); ok && upstreamCodeValue(code) {
					result.codes = append(result.codes, code)
				}
			}
			return
		}
		for _, name := range [...]string{"internal_code", "code", "type"} {
			var code string
			if json.Unmarshal(value[name], &code) != nil {
				var number json.Number
				if json.Unmarshal(value[name], &number) == nil {
					code = number.String()
				}
			}
			if upstreamCodeValue(code) {
				result.codes = append(result.codes, code)
			}
		}
		if result.resetAt == 0 {
			result.resetAt = upstreamResetAt(value)
		}
		visit(value["error"], depth+1)
		visit(value["data"], depth+1)
	}
	visit(body, 0)
	return result
}

// upstreamResetAt reads a reset deadline (epoch seconds) from a JSON object.
// A numeric field is authoritative; a numeric string is accepted because some
// upstream responses stringify numbers. Anything else is ignored.
func upstreamResetAt(value map[string]json.RawMessage) int64 {
	for _, name := range [...]string{"resetAt", "reset_at"} {
		raw := value[name]
		if len(raw) == 0 {
			continue
		}
		var text string
		if json.Unmarshal(raw, &text) != nil {
			text = strings.Trim(strings.TrimSpace(string(raw)), "\"")
		}
		if seconds, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64); err == nil && seconds > 0 {
			return seconds
		}
	}
	return 0
}

func upstreamCodeValue(value string) bool {
	if len(value) == 0 || len(value) > 64 {
		return false
	}
	for _, c := range value {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func (e upstreamFailure) has(code string) bool {
	return slices.Contains(e.codes, code)
}

// resetDeadline converts the parsed resetAt into an absolute deadline. A zero
// time means the response carried no usable hint.
func (e upstreamFailure) resetDeadline() time.Time {
	if e.resetAt <= 0 {
		return time.Time{}
	}
	return time.Unix(e.resetAt, 0)
}

// retryAfterUntil renders the remaining cooldown until deadline as whole
// seconds. An elapsed or far-future deadline yields "" so callers fall back
// to response headers or host defaults.
func retryAfterUntil(deadline, now time.Time) string {
	if deadline.IsZero() || !deadline.After(now) {
		return ""
	}
	remaining := deadline.Sub(now)
	if remaining > chatQuotaResetLimit {
		return ""
	}
	seconds := int64(remaining / time.Second)
	if remaining%time.Second != 0 {
		seconds++
	}
	if seconds <= 0 || seconds > int64(chatQuotaResetLimit/time.Second) {
		return ""
	}
	return strconv.FormatInt(seconds, 10)
}

func chatCorrectionSignals(status int, body []byte) (refused, afterTools bool) {
	if status != http.StatusBadRequest {
		return false, false
	}
	text := strings.ToLower(string(body))
	detail := readUpstreamFailure(body)
	refused = detail.has("11128") || strings.Contains(text, "unapproved channel") || strings.Contains(text, "illegal api invocation")
	afterTools = detail.has("11153") || strings.Contains(text, "must end with a user message")
	return refused, afterTools
}

func chatHTTPFailure(status int, headers map[string][]string, body []byte) *Error {
	if status < 400 || status > 599 {
		status = http.StatusBadGateway
	}
	now := time.Now()
	upstream := readUpstreamFailure(body)
	text := strings.ToLower(string(body))
	code, message := "upstream_http_failed", "WorkBuddy request failed"
	matched := ""
	credentialScoped := false
	switch {
	case upstream.has("10085"):
		code, message, status, matched = "client_version_rejected", "WorkBuddy rejected the client version", http.StatusBadGateway, "10085"
	case upstream.has("11140") || strings.Contains(text, "account has been restricted due to unusual activity") || strings.Contains(text, "账号存在异常行为") || strings.Contains(text, "帳號存在異常行為"):
		code, message, matched = "account_restricted", "WorkBuddy restricted this account; account review is required", "11140"
	case upstream.has("14018") || strings.Contains(text, "credits exhausted") || strings.Contains(text, "额度已用尽"):
		// Credit packages are account-wide, so the refusal applies to every
		// model on the credential until balance or subscription is restored.
		code, message, matched = "credit_package_exhausted", "WorkBuddy requires an active credit package with available balance", "14018"
		credentialScoped = true
	case upstream.has("11159") || messagesSignatureRejected(body):
		code, message, matched = "thinking_signature_rejected", "WorkBuddy rejected a Messages thinking signature", "11159"
	case upstream.has("11153"):
		code, message, matched = "tool_continuation_rejected", "WorkBuddy rejected the tool continuation shape", "11153"
	case upstream.has("11128") || strings.Contains(text, "unapproved channel") || strings.Contains(text, "illegal api invocation"):
		code, message, matched = "channel_rejected", "WorkBuddy rejected the client prompt shape", "11128"
	case upstream.has("context_length_exceeded") || upstream.has("context_window_exceeded") || strings.Contains(text, "maximum context length") || strings.Contains(text, "context window exceeded") || strings.Contains(text, "上下文超限"):
		code, message = "context_length_exceeded", "WorkBuddy rejected a request exceeding the model context limit"
	case upstream.has("6004"):
		// Model-scoped usage frequency limit. The body carries the exact reset
		// deadline, so CPA cools only this model until the account's usage
		// window reopens and the client learns the real retry time.
		code, message, matched = "transient_rate_limit", "WorkBuddy usage frequency limit exceeded", "6004"
		if deadline := upstream.resetDeadline(); retryAfterUntil(deadline, now) != "" {
			message += "; usage resets at " + deadline.UTC().Format(time.RFC3339)
		}
	case upstream.has("14003"):
		// Capacity saturation is model-scoped and carries no deadline; CPA's
		// default transient cooldown applies and other models stay selectable.
		code, message, matched = "transient_rate_limit", "WorkBuddy model capacity is saturated; retry later or switch models", "14003"
	case status == http.StatusForbidden:
		code, message = "model_permission_denied", "WorkBuddy denied access to this model"
	case status == http.StatusTooManyRequests:
		code, message = "rate_limit_exceeded", "WorkBuddy rate limit exceeded"
	case status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout:
		code, message = "upstream_timeout", "WorkBuddy request timed out"
	case status >= 500:
		code, message = "upstream_unavailable", "WorkBuddy service is temporarily unavailable"
	}
	if matched == "" {
		for _, candidate := range upstream.codes {
			if _, err := strconv.ParseUint(candidate, 10, 32); err == nil && len(candidate) <= 9 {
				matched = candidate
				break
			}
		}
	}
	if matched != "" {
		message += " (upstream code " + matched + ")"
	}
	var modelResetAt time.Time
	retryAfter := safeRetryAfter(chatHeader(headers, "Retry-After"))
	if status == http.StatusTooManyRequests {
		// A body resetAt deadline is more precise than any header hint.
		deadline := upstream.resetDeadline()
		if reset := retryAfterUntil(deadline, now); reset != "" {
			retryAfter = reset
			if !credentialScoped && code == "transient_rate_limit" {
				modelResetAt = deadline.UTC()
			}
		}
	}
	return &Error{
		Code:             code,
		Message:          message,
		HTTPStatus:       status,
		UpstreamCode:     matched,
		RetryAfter:       retryAfter,
		CredentialScoped: credentialScoped,
		modelResetAt:     modelResetAt,
	}
}

func safeRetryAfter(value string) string {
	value = strings.TrimSpace(value)
	if len(value) == 0 || len(value) > 128 || !safeValue(value) {
		return ""
	}
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil && seconds <= uint64((1<<63-1)/time.Second) {
		return value
	}
	if _, err := http.ParseTime(value); err == nil {
		return value
	}
	return ""
}
