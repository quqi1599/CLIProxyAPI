package usage

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	failurecontract "github.com/router-for-me/CLIProxyAPI/v7/internal/failure"
	internallogging "github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	coreusage "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

const failureMetadataMaxStringLen = 160

func init() {
	coreusage.RegisterPlugin(&FailureMetadataLogger{})
}

// FailureMetadataLogger emits a safe structured log for failed upstream attempts.
// It never logs request bodies, response bodies, auth IDs, API keys, headers, or raw error text.
type FailureMetadataLogger struct{}

// HandleUsage implements coreusage.Plugin.
func (p *FailureMetadataLogger) HandleUsage(ctx context.Context, record coreusage.Record) {
	if p == nil || !record.Failed {
		return
	}

	attempt := coreusage.RequestAttemptFromContext(ctx)
	shape := coreusage.RequestShapeFromContext(ctx)
	messageCount := record.MessageCount
	if messageCount <= 0 {
		messageCount = shape.MessageCount
	}
	toolCount := record.ToolCount
	if toolCount <= 0 {
		toolCount = shape.ToolCount
	}
	attemptCount := record.AttemptNo
	if attemptCount <= 0 {
		attemptCount = attempt.AttemptNo
	}

	status := failureMetadataStatus(record)
	errorCode := safeFailureMetadataString(record.ErrorCode)
	if errorCode == "" {
		errorCode = safeFailureMetadataString(record.Fail.ErrorCode)
	}
	reasoningEffort := safeFailureMetadataString(record.ReasoningEffort)
	if reasoningEffort == "" {
		reasoningEffort = safeFailureMetadataString(coreusage.ReasoningEffortFromContext(ctx))
	}

	model := safeFailureMetadataString(record.Alias)
	if model == "" {
		model = safeFailureMetadataString(record.Model)
	}

	cancelOrigin := safeFailureMetadataString(internallogging.CancellationOriginFromContext(ctx))
	normalizedStatus, normalizedErrorType, normalizedErrorCode := normalizeFailureMetadataError(status, errorCode)
	failureClass := classifyFailureMetadata(status, errorCode, cancelOrigin)
	if record.Fail.Canonical {
		normalizedStatus = record.Fail.StatusCode
		normalizedErrorType = safeFailureMetadataString(record.Fail.SemanticType)
		normalizedErrorCode = safeFailureMetadataString(record.Fail.SemanticCode)
		if normalizedErrorCode == "" {
			normalizedErrorCode = errorCode
		}
		failureClass = classifyCanonicalFailureMetadata(record.Fail, cancelOrigin)
	}
	fields := log.Fields{
		"event":            "failure_metadata",
		"failure_class":    failureClass,
		"model":            model,
		"endpoint_method":  safeFailureMetadataString(internallogging.GetEndpointMethod(ctx)),
		"endpoint_path":    safeFailureMetadataString(internallogging.GetEndpointPath(ctx)),
		"message_count":    messageCount,
		"tool_count":       toolCount,
		"reasoning_effort": reasoningEffort,
		"attempt_count":    attemptCount,
		"duration_ms":      durationMilliseconds(record.Latency),
	}
	if normalizedStatus > 0 {
		fields["normalized_status"] = normalizedStatus
	}
	if normalizedErrorType != "" {
		fields["error_type"] = normalizedErrorType
	}
	if normalizedErrorCode != "" {
		fields["error_code"] = normalizedErrorCode
	}
	if record.Fail.Canonical {
		fields["retryable"] = record.Fail.Retryable
		fields["output_committed"] = record.Fail.OutputCommitted
		if kind := safeFailureMetadataString(record.Fail.Kind); kind != "" {
			fields["failure_kind"] = kind
		}
		if scope := safeFailureMetadataString(record.Fail.Scope); scope != "" {
			fields["failure_scope"] = scope
			fields["scope"] = scope
		}
		if semanticType := safeFailureMetadataString(record.Fail.SemanticType); semanticType != "" {
			fields["semantic_type"] = semanticType
		}
		if semanticCode := safeFailureMetadataString(record.Fail.SemanticCode); semanticCode != "" {
			fields["semantic_code"] = semanticCode
		}
		if phase := safeFailureMetadataString(record.Fail.StreamPhase); phase != "" {
			fields["stream_phase"] = phase
		}
		if record.Fail.OuterStatus > 0 {
			fields["outer_status"] = record.Fail.OuterStatus
		}
		if record.Fail.RetryAfter != nil {
			fields["retry_after_ms"] = record.Fail.RetryAfter.Milliseconds()
		}
		diagnostic := (failurecontract.UpstreamErrorDiagnostic{
			Param:                record.Fail.UpstreamErrorParam,
			ReportedMaxLength:    record.Fail.UpstreamReportedMaxLength,
			ReportedActualLength: record.Fail.UpstreamReportedActualLength,
			LengthUnit:           record.Fail.UpstreamLengthUnit,
		}).Normalized()
		if diagnostic.Param != "" {
			fields["upstream_error_param"] = diagnostic.Param
		}
		if diagnostic.ReportedMaxLength != nil {
			fields["upstream_reported_max_length"] = *diagnostic.ReportedMaxLength
		}
		if diagnostic.ReportedActualLength != nil {
			fields["upstream_reported_actual_length"] = *diagnostic.ReportedActualLength
		}
		if diagnostic.LengthUnit != "" {
			fields["upstream_length_unit"] = diagnostic.LengthUnit
		}
	}
	if reason := failurecontract.SafeKimiForbiddenReason(record.Fail.UpstreamErrorReason); reason != "" {
		fields["upstream_error_reason"] = reason
	}
	upstreamRequestID := safeFailureMetadataString(record.Fail.UpstreamRequestID)
	if !record.Fail.Canonical {
		upstreamRequestID = failurecontract.SafeKimiRequestID(record.Fail.UpstreamRequestID)
	}
	if upstreamRequestID != "" {
		fields["upstream_request_id"] = upstreamRequestID
	}
	if status > 0 {
		fields["upstream_status"] = status
		fields["status_code"] = status
	}
	if errorCode != "" {
		fields["upstream_error_code"] = errorCode
	}
	if cancelOrigin != "" {
		fields["cancel_origin"] = cancelOrigin
	}
	if requestID := safeFailureMetadataString(resolveFailureMetadataRequestID(ctx, record, attempt)); requestID != "" {
		fields["request_id"] = requestID
	}
	if clientRequestID := safeFailureMetadataString(internallogging.GetClientRequestID(ctx)); clientRequestID != "" {
		fields["client_request_id"] = clientRequestID
	}
	if authIndex := safeFailureMetadataString(record.AuthIndex); authIndex != "" {
		fields["auth_index"] = authIndex
	}
	if routingGroup := safeFailureMetadataString(coreusage.RoutingGroupFromContext(ctx)); routingGroup != "" {
		fields["routing_group"] = routingGroup
	}
	addFailureToolShapeFields(fields, coreusage.ToolShapeFromContext(ctx))
	addFailureDiagnosticFields(fields, coreusage.FailureDiagnosticFromContext(ctx))

	log.WithFields(fields).Warn("failure_metadata")
}

func normalizeFailureMetadataError(status int, errorCode string) (int, string, string) {
	code := strings.Trim(strings.ToLower(strings.TrimSpace(errorCode)), `"'(),:;[]{}<>`)
	if isFailureMetadataContentSafetyCode(code) {
		return http.StatusBadRequest, "invalid_request_error", "content_policy_violation"
	}
	if status <= 0 {
		return 0, "", ""
	}
	switch status {
	case http.StatusUnauthorized:
		return status, "authentication_error", "invalid_api_key"
	case http.StatusForbidden:
		if code == "" {
			code = "permission_error"
		}
		return status, "permission_error", code
	case http.StatusTooManyRequests:
		return status, "rate_limit_error", "rate_limit_exceeded"
	case http.StatusNotFound:
		return status, "invalid_request_error", "model_not_found"
	default:
		if status >= http.StatusInternalServerError {
			return status, "server_error", "internal_server_error"
		}
		if status >= http.StatusBadRequest {
			if code != "" {
				return status, "invalid_request_error", code
			}
			return status, "invalid_request_error", "invalid_request_error"
		}
	}
	return status, "", code
}

func isFailureMetadataContentSafetyCode(code string) bool {
	switch code {
	case "1026", "1027", "1301", "content_policy_violation":
		return true
	default:
		return false
	}
}

func classifyCanonicalFailureMetadata(failure coreusage.Failure, cancelOrigin string) string {
	if cancelOrigin != "" {
		return classifyFailureMetadata(failure.OuterStatus, failure.SemanticCode, cancelOrigin)
	}
	switch strings.ToLower(strings.TrimSpace(failure.Kind)) {
	case "invalid_request", "request_too_large", "unsupported_feature", "context_length_exceeded", "content_safety_blocked", "invalid_thinking_history", "invalid_signature":
		return "request_4xx"
	case "authentication_failed":
		return "auth"
	case "quota_exceeded":
		return "quota"
	case "rate_limited":
		return "rate_limit"
	case "model_unavailable":
		return "model_unavailable"
	case "provider_unavailable", "upstream_protocol_error":
		return "upstream_api_error"
	case "transport_error":
		return "transport"
	case "cancelled":
		return "cancelled"
	case "internal_transform_error":
		return "internal_transform"
	default:
		return classifyFailureMetadata(failure.OuterStatus, failure.SemanticCode, "")
	}
}

func addFailureToolShapeFields(fields log.Fields, shape coreusage.ToolShape) {
	if len(fields) == 0 || !shape.HasData() {
		return
	}
	if shape.DeclaredToolCount > 0 {
		fields["declared_tool_count"] = shape.DeclaredToolCount
	}
	if shape.InteractionCount > 0 {
		fields["tool_interaction_count"] = shape.InteractionCount
	}
	if shape.MCPToolCount > 0 {
		fields["mcp_tool_count"] = shape.MCPToolCount
	}
	if shape.BuiltinToolCount > 0 {
		fields["builtin_tool_count"] = shape.BuiltinToolCount
	}
	if shape.ToolTypes != "" {
		fields["tool_types"] = safeFailureMetadataString(shape.ToolTypes)
	}
	if shape.ToolNameHashes != "" {
		fields["tool_name_hashes"] = safeFailureMetadataString(shape.ToolNameHashes)
	}
}

func addFailureDiagnosticFields(fields log.Fields, diag coreusage.FailureDiagnostic) {
	if len(fields) == 0 || !diag.HasData() {
		return
	}
	if diag.Channel != "" {
		fields["channel"] = safeFailureMetadataString(diag.Channel)
	}
	if diag.CompatName != "" {
		fields["compat_name"] = safeFailureMetadataString(diag.CompatName)
	}
	if diag.CompatKind != "" {
		fields["compat_kind"] = safeFailureMetadataString(diag.CompatKind)
	}
	if diag.CompatKindSource != "" {
		fields["compat_kind_source"] = safeFailureMetadataString(diag.CompatKindSource)
	}
	if diag.CompatMapping != "" {
		fields["compat_mapping"] = safeFailureMetadataString(diag.CompatMapping)
	}
	if diag.UpstreamRequestID != "" {
		if _, exists := fields["upstream_request_id"]; !exists {
			fields["upstream_request_id"] = safeFailureMetadataString(diag.UpstreamRequestID)
		}
	}
	if diag.PayloadBytes > 0 {
		fields["payload_bytes"] = diag.PayloadBytes
	}
	if diag.PayloadFields != "" {
		fields["payload_fields"] = safeFailureMetadataString(diag.PayloadFields)
	}
	if diag.MessageRoles != "" {
		fields["message_roles"] = safeFailureMetadataString(diag.MessageRoles)
	}
	if diag.MessageRoleSequence != "" {
		fields["message_role_sequence"] = safeFailureMetadataString(diag.MessageRoleSequence)
	}
	if diag.MessageContentKinds != "" {
		fields["message_content_kinds"] = safeFailureMetadataString(diag.MessageContentKinds)
	}
	if diag.ContentPartTypes != "" {
		fields["content_part_types"] = safeFailureMetadataString(diag.ContentPartTypes)
	}
	if diag.InputItemTypes != "" {
		fields["input_item_types"] = safeFailureMetadataString(diag.InputItemTypes)
	}
	if diag.Temperature != "" {
		fields["payload_temperature"] = safeFailureMetadataString(diag.Temperature)
	}
	if diag.TopP != "" {
		fields["payload_top_p"] = safeFailureMetadataString(diag.TopP)
	}
	if diag.ToolChoiceType != "" {
		fields["tool_choice_type"] = safeFailureMetadataString(diag.ToolChoiceType)
	}
	if diag.ThinkingType != "" {
		fields["thinking_type"] = safeFailureMetadataString(diag.ThinkingType)
	}
	if diag.ResponseFormatType != "" {
		fields["response_format_type"] = safeFailureMetadataString(diag.ResponseFormatType)
	}
	if diag.ParallelToolCalls != "" {
		fields["parallel_tool_calls"] = safeFailureMetadataString(diag.ParallelToolCalls)
	}
	if diag.AddedFields != "" {
		fields["added_fields"] = safeFailureMetadataString(diag.AddedFields)
	}
	if diag.RemovedFields != "" {
		fields["removed_fields"] = safeFailureMetadataString(diag.RemovedFields)
	}
	if diag.ModifiedFields != "" {
		fields["modified_fields"] = safeFailureMetadataString(diag.ModifiedFields)
	}
	if diag.ToolDefinitionCount > 0 {
		fields["tool_definition_count"] = diag.ToolDefinitionCount
	}
	if diag.ToolCallCount > 0 {
		fields["tool_call_count"] = diag.ToolCallCount
	}
	if diag.AssistantToolCalls > 0 {
		fields["assistant_tool_call_messages"] = diag.AssistantToolCalls
	}
	if diag.ToolResultMessages > 0 {
		fields["tool_result_messages"] = diag.ToolResultMessages
	}
	if diag.ReasoningMessages > 0 {
		fields["reasoning_messages"] = diag.ReasoningMessages
	}
	if diag.MaxTokens > 0 {
		fields["payload_max_tokens"] = diag.MaxTokens
	}
	if diag.MaxCompletionTokens > 0 {
		fields["payload_max_completion_tokens"] = diag.MaxCompletionTokens
	}
	if diag.MaxOutputTokens > 0 {
		fields["payload_max_output_tokens"] = diag.MaxOutputTokens
	}
	if diag.ThinkingBudget > 0 {
		fields["payload_thinking_budget"] = diag.ThinkingBudget
	}
	if diag.MaxContentParts > 0 {
		fields["max_content_parts"] = diag.MaxContentParts
	}
	if diag.StopCount > 0 {
		fields["payload_stop_count"] = diag.StopCount
	}
}

func failureMetadataStatus(record coreusage.Record) int {
	if record.ProviderStatusCode > 0 {
		return record.ProviderStatusCode
	}
	if record.Fail.OuterStatus > 0 {
		return record.Fail.OuterStatus
	}
	if record.Fail.StatusCode > 0 {
		return record.Fail.StatusCode
	}
	return 0
}

func resolveFailureMetadataRequestID(ctx context.Context, record coreusage.Record, attempt coreusage.RequestAttempt) string {
	if requestID := strings.TrimSpace(record.RequestID); requestID != "" {
		return requestID
	}
	if requestID := strings.TrimSpace(attempt.RequestID); requestID != "" {
		return requestID
	}
	return internallogging.GetRequestID(ctx)
}

func durationMilliseconds(latency time.Duration) int64 {
	if latency <= 0 {
		return 0
	}
	return latency.Milliseconds()
}

func classifyFailureMetadata(status int, code, cancelOrigin string) string {
	switch cancelOrigin {
	case internallogging.CancelOriginDownstreamDisconnected:
		return "downstream_disconnected"
	case internallogging.CancelOriginDownstreamDeadline:
		return "downstream_deadline"
	case internallogging.CancelOriginGatewayDeadline:
		return "gateway_deadline"
	case internallogging.CancelOriginUpstreamTimeout:
		return "upstream_timeout"
	case internallogging.CancelOriginInternalAbort:
		return "internal_abort"
	}
	normalizedCode := strings.ToLower(strings.TrimSpace(code))
	switch {
	case strings.Contains(normalizedCode, "empty"):
		return "empty_response"
	case strings.Contains(normalizedCode, "transient_routing"):
		return "transient_routing"
	case strings.Contains(normalizedCode, "timeout") || strings.Contains(normalizedCode, "deadline"):
		return "timeout"
	case strings.Contains(normalizedCode, "rate_limit"):
		return "rate_limit"
	case strings.Contains(normalizedCode, "quota") || strings.Contains(normalizedCode, "insufficient_balance"):
		return "quota"
	case strings.Contains(normalizedCode, "unauthor") || strings.Contains(normalizedCode, "invalid_api_key"):
		return "auth"
	case strings.Contains(normalizedCode, "permission") || strings.Contains(normalizedCode, "forbidden"):
		return "permission"
	case strings.Contains(normalizedCode, "model_not") || strings.Contains(normalizedCode, "model_unsupported"):
		return "model_unavailable"
	case strings.Contains(normalizedCode, "api_error") || strings.Contains(normalizedCode, "internal_server_error"):
		return "upstream_api_error"
	}

	switch {
	case status == http.StatusTooManyRequests:
		return "rate_limit"
	case status == http.StatusUnauthorized:
		return "auth"
	case status == http.StatusPaymentRequired:
		return "quota"
	case status == http.StatusForbidden:
		return "permission"
	case status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout:
		return "timeout"
	case status == http.StatusNotFound:
		return "model_unavailable"
	case status >= http.StatusInternalServerError:
		return "upstream_5xx"
	case status >= http.StatusBadRequest:
		return "request_4xx"
	default:
		return "unknown"
	}
}

func safeFailureMetadataString(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if looksLikeFailureMetadataSecret(value) {
		return "[redacted]"
	}
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, value)
	if len(value) <= failureMetadataMaxStringLen {
		return value
	}
	return value[:failureMetadataMaxStringLen] + "...[truncated " + strconv.Itoa(len(value)-failureMetadataMaxStringLen) + " bytes]"
}

func looksLikeFailureMetadataSecret(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	return strings.HasPrefix(lower, "bearer ") ||
		strings.HasPrefix(lower, "sk-") ||
		strings.HasPrefix(lower, "sk_") ||
		strings.Contains(lower, "api_key=") ||
		strings.Contains(lower, "apikey=") ||
		strings.Contains(lower, "authorization:")
}
