package failure

import (
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
)

var kimiMessageSizeError = regexp.MustCompile(`^total message size [0-9]+ exceeds limit [0-9]+$`)
var kimiTokenLimitError = regexp.MustCompile(`^(invalid request: )?your request exceeded model token limit: [0-9]+ \(requested: [0-9]+\)$`)
var kimiMissingReasoningError = regexp.MustCompile(`^thinking is enabled but reasoning_content is missing in assistant tool call message at index [0-9]+$`)
var kimiDuplicateToolError = regexp.MustCompile(`^function name [^\r\n]{1,128} is duplicated$`)
var kimiParameterError = regexp.MustCompile("^(?:invalid request: )?(?:invalid value for |unsupported |invalid )?[`'\"]?(temperature|top_p|max_tokens|max_completion_tokens|max_output_tokens|reasoning_effort|response_format|tool_choice|presence_penalty|frequency_penalty|top_logprobs|logprobs|n)[`'\"]?(?:[ .:=]|$)")

const (
	KimiModelAccessDenied    = "kimi_model_access_denied"
	KimiServiceAccessDenied  = "kimi_service_access_denied"
	KimiContextAccessDenied  = "kimi_context_access_denied"
	KimiPermissionUnverified = "kimi_permission_unverified"
)

var kimiModelAccessError = regexp.MustCompile(`^your current subscription does not have access to (k3(?:\.2-flash|\.1-pro(?:-highspeed)?|-256k)?|kimi-for-coding(?:-highspeed)?)(?:\.(?:\s|$)|$)`)
var kimiContextAccessError = regexp.MustCompile(`^your current plan supports only (k3|k3\.1-pro|k3\.2-flash) up to 256k context(?:\.(?:\s|$)|$)`)
var kimiRequestID = regexp.MustCompile(`^(?:req[_-])?(?:[0-9A-Fa-f]{32}|[0-9A-Fa-f]{8}-(?:[0-9A-Fa-f]{4}-){3}[0-9A-Fa-f]{12})$`)

// KimiForbiddenDetails is reporting metadata, independent of the retry contract.
type KimiForbiddenDetails struct {
	Reason    string
	RequestID string
}

var kimiForbiddenSentences = map[string]string{
	"we're unable to verify your membership benefits at this time":                   "kimi_membership_verification_unavailable",
	"you've reached your concurrent request limit":                                   "kimi_concurrent_request_limit",
	"you've reached your 5-hour usage limit":                                         "kimi_5h_usage_limit",
	"you've reached your weekly (7-day) usage limit":                                 "kimi_weekly_usage_limit",
	"you've reached your monthly usage limit for this billing cycle":                 "kimi_monthly_usage_limit",
	"your credit balance is insufficient":                                            "kimi_credit_balance_insufficient",
	"your organization's extra usage balance has run out":                            "kimi_organization_extra_usage_exhausted",
	"you've reached the extra usage limit set for your account by your organization": "kimi_account_extra_usage_limit",
}

// SafeKimiForbiddenReason limits SDK-provided diagnostic labels to reviewed values.
func SafeKimiForbiddenReason(reason string) string {
	switch reason {
	case "", KimiModelAccessDenied, KimiServiceAccessDenied, KimiContextAccessDenied:
		return reason
	}
	for _, known := range kimiForbiddenSentences {
		if known == reason {
			return reason
		}
	}
	return ""
}

// SafeKimiRequestID accepts only reviewed upstream identifier formats.
func SafeKimiRequestID(id string) string {
	if kimiRequestID.MatchString(id) {
		return id
	}
	return ""
}

// KimiForbiddenDetailsOf also works for legacy errors without a typed Failure.
func KimiForbiddenDetailsOf(err error) KimiForbiddenDetails {
	if err == nil {
		return KimiForbiddenDetails{}
	}
	var source interface{ KimiForbiddenDetails() KimiForbiddenDetails }
	if errors.As(err, &source) {
		d := source.KimiForbiddenDetails()
		d.Reason = SafeKimiForbiddenReason(d.Reason)
		d.RequestID = SafeKimiRequestID(d.RequestID)
		return d
	}
	return KimiForbiddenDetails{}
}

// ParseKimiForbiddenDetails prefers Kimi's response trace header over request
// IDs returned by compatible endpoints. Never use a completion ID or error prose.
func ParseKimiForbiddenDetails(headers http.Header, body []byte) KimiForbiddenDetails {
	var details KimiForbiddenDetails
	for _, name := range []string{"X-Trace-Id", "X-Msh-Request-Id", "Request-Id", "X-Request-Id"} {
		if values := headers.Values(name); len(values) == 1 {
			if id := SafeKimiRequestID(strings.Trim(values[0], " \t")); id != "" {
				details.RequestID = id
				break
			}
		}
	}
	if !unambiguousDiagnosticJSON(body) {
		return details
	}
	root := gjson.ParseBytes(body)
	envelope := kimiErrorEnvelope(root)
	if !envelope.IsObject() || (!root.Get("error").IsObject() && !root.Get("body.error").IsObject() && envelope.Get("message").Type != gjson.String) {
		return details
	}
	details.Reason = kimiAccessReason(envelope)
	if details.RequestID != "" {
		return details
	}
	ids := []gjson.Result{root.Get("request_id"), envelope.Get("request_id")}
	if !root.Get("error").Exists() && root.Get("body.error").Exists() {
		ids = append(ids, root.Get("body.request_id"))
	}
	for _, id := range ids {
		if id.Type != gjson.String || !kimiRequestID.MatchString(id.Str) {
			continue
		}
		if details.RequestID != "" && details.RequestID != id.Str {
			details.RequestID = ""
			return details
		}
		details.RequestID = id.Str
	}
	return details
}

// KimiAccessDiagnostic recognizes documented permission errors without
// returning the provider's message or upgrade URL.
func KimiAccessDiagnostic(body []byte) string {
	return kimiAccessReason(kimiErrorObject(body))
}

func kimiAccessReason(root gjson.Result) string {
	value := root.Get("message")
	if value.Type != gjson.String || len(value.Str) > 4096 {
		return ""
	}
	message := strings.ToLower(strings.TrimSpace(value.Str))
	switch {
	case kimiModelAccessError.MatchString(message):
		return KimiModelAccessDenied
	case strings.HasPrefix(message, "your current subscription does not have access to kimi code right now."),
		message == "your current subscription does not have access to kimi code":
		return KimiServiceAccessDenied
	case kimiContextAccessError.MatchString(message):
		return KimiContextAccessDenied
	}

	// Only a complete documented first sentence supplies a new reason. An
	// unrecognized permission response is not evidence of exhausted quota.
	sentence, _, _ := strings.Cut(message, ".")
	return kimiForbiddenSentences[sentence]
}

// KimiRejectionDiagnostic recognizes request-validation failures from a bounded,
// unambiguous error envelope. Outputs are fixed labels, not upstream prose,
// parameter values, function names, request content or credentials. Recognition
// is diagnostic only; the caller retains request-scoped, non-retryable errors.
func KimiRejectionDiagnostic(body []byte) (code, param, message string) {
	root := kimiErrorObject(body)
	if !root.IsObject() {
		return "", "", ""
	}
	for _, key := range []string{"code", "type"} {
		if value := root.Get(key); value.Exists() && value.Type != gjson.Null {
			if value.Type != gjson.String {
				return "", "", ""
			}
			switch value.Str {
			case "", "invalid_request", "invalid_request_error", "bad_request_error":
			default:
				return "", "", ""
			}
		}
	}
	value := root.Get("message")
	if value.Type != gjson.String || len(value.Str) > 4096 {
		return "", "", ""
	}
	text := strings.ToLower(strings.TrimSpace(value.Str))
	switch {
	case kimiMessageSizeError.MatchString(text):
		return "kimi_message_size_exceeded", "messages", "Kimi rejected the total message size; reduce conversation or tool-result size"
	case kimiTokenLimitError.MatchString(text):
		return "kimi_context_length_exceeded", "messages", "Kimi rejected the request token length; reduce the context to the model and account limit"
	case kimiMissingReasoningError.MatchString(text):
		return "kimi_thinking_history_missing", "messages[].reasoning_content", "Kimi requires original reasoning_content on assistant tool calls; preserve the returned thinking history"
	case kimiDuplicateToolError.MatchString(text):
		return "kimi_duplicate_tool_name", "tools[].function.name", "Kimi rejected duplicate function names; use unique tool names"
	case strings.HasPrefix(text, "your model id does not exist,"):
		return "kimi_model_id_invalid", "model", "Kimi rejected the upstream model ID; check the model mapping"
	case strings.HasPrefix(text, "k3.2 flash does not support disabled thinking mode."):
		return "kimi_thinking_required", "thinking", "Kimi K3.2 Flash requires thinking; keep thinking enabled"
	case strings.HasPrefix(text, "k3.1 pro does not support disabled thinking mode."):
		return "kimi_thinking_required", "thinking", "Kimi K3.1 requires thinking; keep thinking enabled"
	case strings.HasPrefix(text, "invalid request: unsupported image url:"):
		return "kimi_image_url_unsupported", "messages[].content[].image_url", "Kimi rejected an image URL; use a supported URL or data URL"
	}
	if match := kimiParameterError.FindStringSubmatch(text); match != nil &&
		(strings.Contains(text, "invalid") || strings.Contains(text, "not supported") || strings.Contains(text, "unsupported") || strings.Contains(text, "must be") || strings.Contains(text, "out of range")) {
		return "kimi_request_parameter_invalid", match[1], "Kimi rejected the request parameter " + match[1] + "; check the supported values for this model"
	}
	return "", "", ""
}

func kimiErrorObject(body []byte) gjson.Result {
	if !unambiguousDiagnosticJSON(body) {
		return gjson.Result{}
	}
	return kimiErrorEnvelope(gjson.ParseBytes(body))
}

func kimiErrorEnvelope(root gjson.Result) gjson.Result {
	if envelope := root.Get("error"); envelope.Exists() {
		return envelope
	}
	if envelope := root.Get("body.error"); envelope.Exists() {
		return envelope
	}
	return root
}
