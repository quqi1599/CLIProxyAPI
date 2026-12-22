package failure

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestKimiForbiddenDetails(t *testing.T) {
	const trace = "0123456789abcdef0123456789abcdef"
	const requestID = "123e4567-e89b-12d3-a456-426614174000"
	for _, tc := range []struct{ message, want string }{
		{"Your current subscription does not have access to k3.2-flash.", KimiModelAccessDenied},
		{"Your current plan supports only K3.2-Flash up to 256K context.", KimiContextAccessDenied},
		{"Your current subscription does not have access to k3.2-flash-other.", ""},
		{"We're unable to verify your membership benefits at this time.", "kimi_membership_verification_unavailable"},
		{"You've reached your concurrent request limit.", "kimi_concurrent_request_limit"},
		{"You've reached your 5-hour usage limit.", "kimi_5h_usage_limit"},
		{"You've reached your weekly (7-day) usage limit.", "kimi_weekly_usage_limit"},
		{"You've reached your monthly usage limit for this billing cycle.", "kimi_monthly_usage_limit"},
		{"Your credit balance is insufficient.", "kimi_credit_balance_insufficient"},
		{"Your organization's Extra Usage balance has run out.", "kimi_organization_extra_usage_exhausted"},
		{"You've reached the Extra Usage limit set for your account by your organization.", "kimi_account_extra_usage_limit"},
		{"Customer text quotes: You've reached your concurrent request limit.", ""},
		{"You've reached your concurrent request limit for private-suffix.", ""},
	} {
		t.Run(tc.message, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{"error": map[string]string{"message": tc.message + " private-upstream-detail"}, "request_id": requestID})
			if err != nil {
				t.Fatal(err)
			}
			headers := http.Header{"X-Trace-Id": {trace}, "X-Request-Id": {requestID}}
			got := ParseKimiForbiddenDetails(headers, body)
			if got.Reason != tc.want || got.RequestID != trace || SafeKimiForbiddenReason(tc.want) != tc.want {
				t.Fatalf("unexpected diagnostic: %+v", got)
			}
		})
	}
	for _, tc := range []struct {
		name, body, want string
		headers          http.Header
	}{
		{"vendor trace on malformed response", "not JSON", trace, http.Header{"X-Trace-Id": {trace}}},
		{"valid error body fallback", `{"body":{"error":{"request_id":"` + requestID + `"}}}`, requestID, nil},
		{"ambiguous header uses valid independent body", `{"error":{},"request_id":"` + requestID + `"}`, requestID, http.Header{"X-Trace-Id": {trace, trace}}},
		{"invalid header does not mask request id", "opaque", requestID, http.Header{"X-Trace-Id": {"sk-private-value"}, "Request-Id": {requestID}}},
		{"unsafe header", "{}", "", http.Header{"X-Trace-Id": {trace + "\r\nsecret"}}},
		{"ignore local id", `{"error":{},"request_id":"abcd1234"}`, "", nil},
		{"ignore free-form text", `{"error":{"message":"private","request_id":"private-value"}}`, "", nil},
		{"ignore completion id", `{"id":"` + trace + `","error":{"message":"refused"}}`, "", nil},
		{"ignore request-shaped body", `{"messages":[],"request_id":"` + trace + `"}`, "", nil},
		{"ignore unrelated nested error", `{"error":{"message":"refused"},"body":{"error":{"request_id":"` + trace + `"}}}`, "", nil},
		{"conflicting request ids", `{"request_id":"` + trace + `","error":{"request_id":"` + requestID + `"}}`, "", nil},
		{"reject duplicate body fields", `{"error":{"message":"refused"},"request_id":"` + trace + `","request_id":"` + requestID + `"}`, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseKimiForbiddenDetails(tc.headers, []byte(tc.body))
			if got.Reason != "" || got.RequestID != tc.want {
				t.Fatalf("unexpected diagnostic: %+v", got)
			}
		})
	}
}

func TestKimiRejectionDiagnostic(t *testing.T) {
	for _, tc := range []struct{ message, code, param string }{
		{"total message size 3000000 exceeds limit 2000000", "kimi_message_size_exceeded", "messages"},
		{"Invalid request: Your request exceeded model token limit: 262144 (requested: 270000)", "kimi_context_length_exceeded", "messages"},
		{"thinking is enabled but reasoning_content is missing in assistant tool call message at index 2", "kimi_thinking_history_missing", "messages[].reasoning_content"},
		{"function name private-customer-tool is duplicated", "kimi_duplicate_tool_name", "tools[].function.name"},
		{"Your model id does not exist, recognized as private-customer-model", "kimi_model_id_invalid", "model"},
		{"K3.2 Flash does not support disabled thinking mode. private-customer", "kimi_thinking_required", "thinking"},
		{"K3.1 Pro does not support disabled thinking mode. private-customer", "kimi_thinking_required", "thinking"},
		{"Invalid request: unsupported image url: https://private-customer.invalid/secret", "kimi_image_url_unsupported", "messages[].content[].image_url"},
		{"temperature must be 1; private-customer", "kimi_request_parameter_invalid", "temperature"},
		{"Invalid value for 'response_format': private-customer", "kimi_request_parameter_invalid", "response_format"},
		{"Invalid value for 'frequency_penalty': private-customer", "kimi_request_parameter_invalid", "frequency_penalty"},
		{"Invalid request: top_logprobs out of range: private-customer", "kimi_request_parameter_invalid", "top_logprobs"},
		{"Invalid value for 'nested_customer_field': private-customer", "", ""},
		{"private-customer mentions temperature and invalid", "", ""},
		{"temperature documentation is helpful", "", ""},
	} {
		t.Run(tc.code+tc.param+tc.message[:6], func(t *testing.T) {
			body, _ := json.Marshal(map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": tc.message}})
			code, param, message := KimiRejectionDiagnostic(body)
			if code != tc.code || param != tc.param || strings.Contains(message, "private-customer") {
				t.Fatalf("unexpected diagnostic: code=%q param=%q message=%q", code, param, message)
			}
			if tc.code == "kimi_request_parameter_invalid" && !strings.Contains(message, tc.param) {
				t.Fatalf("public message does not identify %q: %q", tc.param, message)
			}
			if normalized := (UpstreamErrorDiagnostic{Param: param}).Normalized(); normalized.Param != param {
				t.Fatalf("parameter lost before usage: %q -> %q", param, normalized.Param)
			}
		})
	}
}

func TestKimiRejectionDiagnosticRejectsUntrustedEnvelopes(t *testing.T) {
	for _, body := range []string{
		`{"error":{"code":"content_policy_violation","message":"temperature must be 1"}}`,
		`{"error":{"type":"permission_error","message":"temperature must be 1"}}`,
		`{"error":{"type":400,"message":"temperature must be 1"}}`,
		`{"error":{"message":"temperature must be 1","message":"private"}}`,
		`{"error":{"message":"temperature must be 1"},"error":{"message":"private"}}`,
		`{"messages":[{"content":"temperature must be 1"}]}`,
		`{"error":{"message":{"text":"temperature must be 1"}}}`,
		`{"error":{"message":"temperature must be 1` + strings.Repeat("x", 4096) + `"}}`,
		`{"error":{"message":"temperature must be 1"}} trailing`,
	} {
		if code, param, message := KimiRejectionDiagnostic([]byte(body)); code != "" || param != "" || message != "" {
			t.Fatalf("ambiguous or non-validation error classified: %q %q %q", code, param, message)
		}
	}
}
