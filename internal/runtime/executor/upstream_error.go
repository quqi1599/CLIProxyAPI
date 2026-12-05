package executor

import (
	"net/http"
	"strings"

	failurecontract "github.com/router-for-me/CLIProxyAPI/v7/internal/failure"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/tidwall/gjson"
)

var safeUpstreamErrorIdentifiers = map[string]struct{}{
	"1000": {}, "1026": {}, "1027": {}, "1234": {}, "1301": {},
	"authentication_error": {}, "auth_unavailable": {}, "billing_cycle_quota": {},
	"content_policy_violation": {}, "context_length_exceeded": {}, "context_too_large": {},
	"data_inspection_failed": {}, "datainspectionfailed": {}, "deadline_exceeded": {},
	"empty_upstream_response": {}, "failed_precondition": {}, "insufficient_balance": {},
	"insufficient_quota": {}, "invalid_api_key": {}, "invalid_function_arguments": {},
	"invalid_grant": {}, "invalid_request": {}, "invalid_request_error": {},
	"invalid_thinking_history": {}, "invalidargument": {}, "invalid_parameter": {}, "model_not_found": {},
	"model_not_supported": {}, "not_found": {}, "overloaded": {}, "overloaded_error": {},
	"permission_denied": {}, "permission_denied_error": {}, "permission_error": {}, "policy_denied": {},
	"previous_response_not_found": {}, "quota_exceeded": {}, "quota_exhausted": {}, "rate_limit": {}, "rate_limit_error": {},
	"rate_limit_exceeded": {}, "request_feature_unsupported": {}, "request_too_large": {}, "resource_exhausted": {},
	"server_error": {}, "string_above_max_length": {}, "thinking_signature_invalid": {}, "timeout": {}, "unauthenticated": {},
	"unknown": {}, "unavailable": {}, "upstream_response_too_large": {},
	"upstream_timeout": {}, "usage_limit_reached": {}, "websocket_connection_limit_reached": {},
}

func newUpstreamStatusErr(statusCode int, headers http.Header, contentType string, body []byte, providerKind ...string) (result statusErr) {
	if statusCode == http.StatusForbidden && len(providerKind) > 0 && providerKind[0] == "kimi" {
		// Some request-scoped failures return early with a normalized 400.
		// They still have an upstream 403 response to correlate.
		defer func() { result = withKimiAccessDiagnostic(result, "kimi", body) }()
	}
	message, errorCode := safeUpstreamFailureMessage(contentType, body)
	var clonedHeaders http.Header
	if headers != nil {
		clonedHeaders = headers.Clone()
	}
	result = statusErr{
		code:               statusCode,
		providerStatusCode: statusCode,
		msg:                message,
		errorCode:          errorCode,
		headers:            clonedHeaders,
	}
	if errorCode == "string_above_max_length" && statusCode != http.StatusRequestEntityTooLarge {
		result.code = http.StatusBadRequest
		result.failure = &failurecontract.Failure{
			Kind: failurecontract.InvalidRequest, Scope: failurecontract.ScopeRequest,
			HTTPStatus: http.StatusBadRequest, OuterStatus: statusCode,
			ProviderCode: errorCode, SemanticCode: errorCode, SemanticType: "invalid_request_error",
			Retryable: false, PublicMessage: message,
			ErrorDiagnostic: upstreamFailureDiagnostic(body, errorCode),
		}
		return result
	}
	if statusCode != http.StatusRequestEntityTooLarge && (errorCode == "1301" || errorCode == "content_policy_violation") {
		result.code = http.StatusBadRequest
		result.failure = &failurecontract.Failure{
			Kind: failurecontract.ContentSafetyBlocked, Scope: failurecontract.ScopeRequest,
			HTTPStatus: http.StatusBadRequest, OuterStatus: statusCode,
			ProviderCode: errorCode, SemanticCode: "content_policy_violation",
			SemanticType: "invalid_request_error", Retryable: false, PublicMessage: message,
		}
	}
	if statusCode == http.StatusRequestEntityTooLarge {
		if result.errorCode == "" {
			result.errorCode = "request_too_large"
		}
		result.failure = &failurecontract.Failure{
			Kind:            failurecontract.RequestTooLarge,
			Scope:           failurecontract.ScopeRequest,
			HTTPStatus:      http.StatusRequestEntityTooLarge,
			ProviderCode:    result.errorCode,
			Retryable:       false,
			PublicMessage:   result.msg,
			ErrorDiagnostic: upstreamFailureDiagnostic(body, result.errorCode),
		}
	}
	if len(providerKind) > 0 {
		result = withMiniMaxRejectionDiagnostic(result, providerKind[0], body)
		return withKimiRejectionDiagnostic(result, providerKind[0], body)
	}
	return result
}

func withKimiAccessDiagnostic(result statusErr, kind string, body []byte) statusErr {
	if kind != "kimi" || result.ProviderStatusCode() != http.StatusForbidden {
		return result
	}
	details := failurecontract.ParseKimiForbiddenDetails(result.headers, upstreamJSONErrorBody(body))
	result = classifyKimiAccessFailure(result, details.Reason, body)
	if f := result.failure; f != nil && (f.Kind == failurecontract.InvalidRequest || f.Kind == failurecontract.ContentSafetyBlocked) {
		details.Reason = ""
	}
	if details == (failurecontract.KimiForbiddenDetails{}) {
		return result
	}
	result.kimiForbidden = details
	var evidence strings.Builder
	if details.Reason != "" {
		evidence.WriteString("kimi_reason=" + details.Reason + " ")
	}
	if details.RequestID != "" {
		evidence.WriteString("kimi_upstream_request_id=" + details.RequestID + " ")
	}
	result.msg = evidence.String() + result.msg
	if f := result.failure; f != nil {
		f.PublicMessage = result.msg
		if details.RequestID != "" {
			f.UpstreamRequestID = details.RequestID
		}
	}
	return result
}

// Supplemental evidence must not change a previously classified failure or
// alter which credentials a request is allowed to try.
func classifyKimiAccessFailure(result statusErr, code string, body []byte) statusErr {
	if result.code != http.StatusForbidden {
		return result
	}
	if f := result.failure; f != nil && (f.Scope == failurecontract.ScopeRequest || f.Scope == failurecontract.ScopeProvider ||
		f.Kind == failurecontract.QuotaExceeded || f.Kind == failurecontract.RateLimited) {
		return result
	}
	switch result.errorCode {
	case "invalid_request", "invalid_request_error", "invalid_parameter", "invalid_function_arguments":
		result.failure = &failurecontract.Failure{
			Kind: failurecontract.InvalidRequest, Scope: failurecontract.ScopeRequest,
			HTTPStatus: result.code, OuterStatus: result.ProviderStatusCode(),
			ProviderCode: result.errorCode, SemanticType: "invalid_request_error", PublicMessage: result.msg,
		}
		return result
	}

	scope, failureKind := failurecontract.ScopeModel, failurecontract.UpstreamProtocolError
	switch code {
	case failurecontract.KimiModelAccessDenied:
		failureKind = failurecontract.ModelUnavailable
	case failurecontract.KimiServiceAccessDenied:
		scope, failureKind = failurecontract.ScopeCredential, failurecontract.AuthenticationFailed
	case failurecontract.KimiContextAccessDenied:
		scope, failureKind = failurecontract.ScopeRequest, failurecontract.ContextLengthExceeded
	default:
		message := strings.ToLower(result.msg)
		if (result.failure != nil && result.failure.Scope == failurecontract.ScopeCredential) ||
			openAICompatPaymentLikeMessage(message) || openAICompatQuotaLikeMessage(message) ||
			strings.Contains(message, "cloudflare challenge") ||
			openAICompatAuthenticationFailure(message, result.errorCode) {
			return result
		}
		if openAICompatContentSafetyFailure(http.StatusForbidden, message, result.errorCode) {
			code = "content_policy_violation"
			scope, failureKind = failurecontract.ScopeRequest, failurecontract.ContentSafetyBlocked
		} else {
			code = failurecontract.KimiPermissionUnverified
		}
	}

	if result.retryAfter == nil {
		result.retryAfter = openAICompatRetryAfter(result.headers, body)
	}
	providerCode := result.errorCode
	result.errorCode = code
	result.msg = code + ": " + result.msg
	result.failure = &failurecontract.Failure{
		Kind: failureKind, Scope: scope, HTTPStatus: result.code, OuterStatus: result.ProviderStatusCode(),
		ProviderCode: providerCode, SemanticCode: code, SemanticType: "permission_error",
		RetryAfter: result.retryAfter, PublicMessage: result.msg,
	}
	return result
}

func withKimiRejectionDiagnostic(result statusErr, kind string, body []byte) statusErr {
	if kind != "kimi" || (result.ProviderStatusCode() != http.StatusBadRequest && result.ProviderStatusCode() != http.StatusUnprocessableEntity) {
		return result
	}
	switch result.errorCode {
	case "", "invalid_request", "invalid_request_error", "bad_request_error":
	default:
		return result
	}
	if result.failure != nil && (result.failure.Kind != failurecontract.InvalidRequest || result.failure.Scope != failurecontract.ScopeRequest || result.failure.OutputCommitted) {
		return result
	}
	code, param, message := failurecontract.KimiRejectionDiagnostic(upstreamJSONErrorBody(body))
	if code == "" {
		return result
	}
	// Keep the provider's status, headers and retry hint for diagnostics. The
	// recognized request rejection must not trigger credential rotation.
	result.errorCode, result.msg = code, message
	result.failure = &failurecontract.Failure{
		Kind: failurecontract.InvalidRequest, Scope: failurecontract.ScopeRequest,
		HTTPStatus: result.code, OuterStatus: result.ProviderStatusCode(),
		ProviderCode: code, SemanticCode: code, SemanticType: "invalid_request_error",
		Retryable: false, RetryAfter: result.retryAfter, PublicMessage: message,
		ErrorDiagnostic: failurecontract.UpstreamErrorDiagnostic{Param: param}.Normalized(),
	}
	return result
}

// Match the same ordered code/type paths used by safeUpstreamIdentifiers. Do
// not combine a parameter from an outer wrapper with an inner error's code.
func upstreamFailureDiagnostic(body []byte, errorCode string) failurecontract.UpstreamErrorDiagnostic {
	if errorCode == "" {
		return failurecontract.UpstreamErrorDiagnostic{}
	}
	jsonBody := upstreamJSONErrorBody(body)
	for _, candidate := range []struct{ field, envelope string }{
		{"error.code", "error"}, {"body.error.code", "body.error"}, {"code", ""},
		{"error.err_code", "error"}, {"error_code", ""},
		{"error.type", "error"}, {"body.error.type", "body.error"}, {"type", ""},
	} {
		value := gjson.GetBytes(jsonBody, candidate.field)
		if value.Type == gjson.String && strings.ToLower(strings.TrimSpace(value.Str)) == errorCode {
			return failurecontract.ParseUpstreamErrorDiagnosticAt(jsonBody, candidate.envelope)
		}
	}
	return failurecontract.UpstreamErrorDiagnostic{}
}

func withMiniMaxRejectionDiagnostic(result statusErr, kind string, body []byte) statusErr {
	if kind != "minimax" || (result.code != 400 && result.code != 422) {
		return result
	}
	switch result.errorCode {
	case "", "invalid_request", "invalid_request_error", "bad_request_error":
	default:
		return result
	}
	if result.failure != nil && (result.failure.Kind != failurecontract.InvalidRequest || result.failure.Scope != failurecontract.ScopeRequest) {
		return result
	}
	code, message := helps.MiniMaxRejectionDiagnostic(upstreamJSONErrorBody(body))
	if code == "" {
		return result
	}
	result.errorCode, result.msg = code, message
	result.failure = &failurecontract.Failure{
		Kind: failurecontract.InvalidRequest, Scope: failurecontract.ScopeRequest,
		HTTPStatus: result.code, OuterStatus: result.ProviderStatusCode(),
		ProviderCode: code, SemanticCode: code, SemanticType: "invalid_request_error",
		Retryable: false, PublicMessage: message,
	}
	return result
}

func safeUpstreamFailureMessage(contentType string, body []byte) (string, string) {
	errorCode, errorType, errorStatus := safeUpstreamIdentifiers(body)
	reasons := safeUpstreamFailureReasons(body, errorCode, errorType, errorStatus)
	parts := []string{"upstream request failed"}
	if len(reasons) > 0 {
		parts = append(parts, "reason="+strings.Join(reasons, ","))
	}
	if errorCode != "" {
		parts = append(parts, "error_code="+errorCode)
	}
	if errorType != "" && errorType != errorCode {
		parts = append(parts, "error_type="+errorType)
	}
	if errorStatus != "" && errorStatus != errorCode && errorStatus != errorType {
		parts = append(parts, "error_status="+errorStatus)
	}
	parts = append(parts, helps.SummarizeErrorBody(contentType, body))
	if errorCode == "" {
		errorCode = errorType
	}
	return strings.Join(parts, " "), errorCode
}

func safeUpstreamIdentifiers(body []byte) (string, string, string) {
	jsonBody := upstreamJSONErrorBody(body)
	return firstSafeUpstreamIdentifier(jsonBody,
			"error.code", "body.error.code", "code", "error.err_code", "error_code"),
		firstSafeUpstreamIdentifier(jsonBody,
			"error.type", "body.error.type", "type"),
		firstSafeUpstreamIdentifier(jsonBody,
			"error.status", "body.error.status", "status")
}

func upstreamJSONErrorBody(body []byte) []byte {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" || gjson.Valid(trimmed) {
		return []byte(trimmed)
	}
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if len(line) < len("data:") || !strings.EqualFold(line[:len("data:")], "data:") {
			continue
		}
		payload := strings.TrimSpace(line[len("data:"):])
		if payload != "" && payload != "[DONE]" && gjson.Valid(payload) {
			return []byte(payload)
		}
	}
	return body
}

func firstSafeUpstreamIdentifier(body []byte, paths ...string) string {
	for _, path := range paths {
		value := gjson.GetBytes(body, path)
		if !value.Exists() {
			continue
		}
		candidate := strings.ToLower(strings.TrimSpace(value.String()))
		if candidate == "" {
			candidate = strings.ToLower(strings.TrimSpace(value.Raw))
		}
		if _, ok := safeUpstreamErrorIdentifiers[candidate]; ok {
			return candidate
		}
	}
	return ""
}

func safeUpstreamFailureReasons(body []byte, errorCode, errorType, errorStatus string) []string {
	lower := strings.ToLower(strings.TrimSpace(string(body)))
	reasons := make([]string, 0, 8)
	add := func(reason string) {
		if reason == "" {
			return
		}
		for _, existing := range reasons {
			if existing == reason {
				return
			}
		}
		reasons = append(reasons, reason)
	}
	contains := func(patterns ...string) bool {
		for _, pattern := range patterns {
			if pattern != "" && strings.Contains(lower, pattern) {
				return true
			}
		}
		return false
	}
	identifierIs := func(candidates ...string) bool {
		for _, candidate := range candidates {
			if errorCode == candidate || errorType == candidate || errorStatus == candidate {
				return true
			}
		}
		return false
	}

	if len(body) == 0 {
		add("empty upstream response")
	}
	if identifierIs("model_not_found", "model_not_supported") || contains(
		"requested model is not supported", "requested model is unsupported", "requested model is unavailable",
		"requested model does not exist", "requested model is not available", "model is not supported",
		"model not supported", "model does not exist", "model not exist", "model not found", "unsupported model",
		"model unavailable", "not available for your plan", "not available for your account",
		"not available for this account", "not enabled for your account", "not enabled for this account",
		"does not have access to model", "model has been disabled", "模型不存在", "模型未开通", "模型不可用", "没有该模型权限",
	) {
		add("model_not_supported model unavailable")
	}
	if identifierIs("billing_cycle_quota", "insufficient_balance", "insufficient_quota", "quota_exceeded", "quota_exhausted", "usage_limit_reached") || contains(
		"usage limit", "billing cycle", "quota will be refreshed", "refreshed in the next cycle",
		"monthly quota", "insufficient balance", "balance insufficient", "quota exhausted", "quota_exhausted",
		"用量上限", "账期", "额度已用尽", "额度不足", "余额不足", "账户余额不足", "帐户余额不足",
	) {
		add("usage limit billing cycle quota will be refreshed")
	}
	if identifierIs("rate_limit", "rate_limit_error", "rate_limit_exceeded", "resource_exhausted") || contains(
		"rate limit", "rate_limit", "too many requests", "resource exhausted", "频率限制",
	) {
		add("rate limit")
	}
	if identifierIs("invalid_grant") || contains(`"error":"invalid_grant"`, `"code":"invalid_grant"`, `"error_code":"invalid_grant"`) {
		add("invalid_grant")
	}
	if contains("challenge-platform", "cf-mitigated", "cloudflare challenge") || strings.Contains(lower, "cloudflare") && strings.Contains(lower, "<html") {
		add("cloudflare challenge")
	}
	if identifierIs("context_length_exceeded", "context_too_large") || contains(
		"context window exceeds limit", "context window exceeded", "context length exceeded", "context length exceeds",
		"context_length_exceeded", "maximum context", "context too long", "too many tokens",
	) {
		add("context_length_exceeded")
	}
	if identifierIs("request_feature_unsupported") || contains(
		"request_feature_unsupported", "minimax anthropic compatibility does not support output_config.format",
	) {
		add("request_feature_unsupported")
	}
	if identifierIs("invalidargument", "invalid_parameter") || contains("invalidparameter", "invalid parameter") {
		add("invalidparameter")
	}
	if identifierIs("invalid_thinking_history") || contains("reasoning_content") && contains(
		"must be fully passed back", "must completely pass back", "must be completely returned",
		"must be included", "must include", "is required", "required field", "missing", "incomplete",
		"必须完整回传", "必须传回", "缺少", "不完整",
	) {
		add("invalid_thinking_history reasoning_content incomplete")
	}
	if contains("out of supported range") {
		for _, field := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
			if strings.Contains(lower, field) {
				add(field + " out of supported range")
				break
			}
		}
	}
	if identifierIs("previous_response_not_found") || contains("items are not persisted", "previous_response_not_found") {
		add("item with id not found items are not persisted when `store` is set to false")
	}
	if identifierIs("content_policy_violation", "data_inspection_failed", "datainspectionfailed", "1301") || contains(
		"request was rejected", "content blocked", "content_policy_violation", "data_inspection_failed",
		"data may contain inappropriate content", "有敏感内容", "敏感内容", "内容安全", "安全策略",
	) {
		add("content_policy_violation content blocked")
	}
	if identifierIs("1026") || contains("input new_sensitive") {
		add("input new_sensitive 1026")
	}
	if identifierIs("1027") || contains("output new_sensitive") {
		add("output new_sensitive 1027")
	}
	if identifierIs("1000") && contains("unknown error") {
		add("unknown error 1000")
	}
	if contains("deepseek_official_image_input") {
		add("deepseek_official_image_input")
	}
	if contains("large_claude_tool_history") {
		add("large_claude_tool_history")
	}
	if contains("thinking mode does not support this tool_choice") {
		add("thinking mode does not support this tool_choice")
	}
	if contains("invalid schema for function") && contains("null is not of type") && contains("array") {
		add("invalid schema for function null is not of type array")
	}
	if contains("no available key", "no available api key", "no available channel", "channel unavailable", "upstream unavailable", "provider unavailable", "no healthy upstream", "无可用 key", "无可用key", "无可用渠道", "渠道不可用", "上游不可用") {
		add("upstream unavailable")
	}
	if identifierIs("overloaded", "overloaded_error") || contains("upstream overloaded", "service overloaded") {
		add("upstream overloaded")
	}
	if identifierIs("unknown") {
		add(`{"status":"UNKNOWN"}`)
	}
	for _, pattern := range []string{
		"connection reset by peer", "broken pipe", "unexpected eof", "read: eof", "write: eof",
		"server closed idle connection", "use of closed network connection", "i/o timeout", "io timeout",
		"tls handshake timeout", "timeout awaiting response headers", "client timeout exceeded",
		"context deadline exceeded", "connection refused", "connection aborted",
	} {
		if strings.Contains(lower, pattern) {
			add(pattern)
			break
		}
	}
	return reasons
}
