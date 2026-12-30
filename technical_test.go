package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

var performanceModels = []string{"gpt-6.3-astra", "claude-opus-5-5", chainFirst, chainLast}

func performanceRequest(t *testing.T, format string) (*fakeHostCalls, []byte) {
	t.Helper()
	config, err := json.Marshal(lifecycleRequest{ConfigYAML: []byte(`table_path: testdata/models.yaml
jev_base_url: http://127.0.0.1:1
jev_api_key_env: UNUSED_TEST_KEY
refusal_fallback:
  - {alias: guarded, primary: one, fallback: two}
technical_failover:
  - alias: performance
    primary: gpt-6.3-astra
    fallback: [claude-opus-5-5, asteras/canopus, orcarouter/auto-cyber, claude-opus-5-5]
  - {alias: guarded, primary: one, fallback: two}
  - {alias: nested, primary: guarded, fallback: two}
  - {alias: recursive, primary: one, fallback: recursive}
`)})
	if err != nil {
		t.Fatal(err)
	}
	if err := configure(config); err != nil {
		t.Fatal(err)
	}
	fake := newFakeHostCalls()
	installFakeHost(t, fake)
	body := toolFailureBody(4)
	if format == "openai-response" {
		body = []byte(`{"input":"hello"}`)
	}
	req := rpcExecutorRequest{StreamID: "client", ExecutorRequest: pluginapi.ExecutorRequest{
		Model: "performance", SourceFormat: format, OriginalRequest: body,
	}}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return fake, raw
}

func TestTechnicalRouting(t *testing.T) {
	configureChainTest(t)
	for _, model := range modelRegistration().Models {
		if model.ID == "performance" {
			t.Fatal("performance registered without configuration")
		}
	}
	fake, _ := performanceRequest(t, "openai")
	models := modelRegistration().Models
	if len(models) != 3 || models[1].ID != "guarded" || models[2].ID != "performance" {
		t.Fatalf("unexpected catalog: %+v", models)
	}
	req := pluginapi.ModelRouteRequest{RequestedModel: "performance", SourceFormat: "openai", Body: toolFailureBody(4)}
	raw, err := routeModel(marshalRoute(t, req))
	if err != nil {
		t.Fatal(err)
	}
	route := decodeRouteResponse(t, raw)
	_, queued := pending.Load(requestKey(req.SourceFormat, req.Headers, req.Body))
	if !route.Handled || route.TargetKind != pluginapi.ModelRouteTargetSelf || queued || len(fake.logs) != 0 {
		t.Fatalf("route=%+v pending=%v logs=%v", route, queued, fake.logs)
	}
}

const performanceHeader = `orcarouter/auto-cyber;technical-failover;failed_from=["gpt-6.3-astra","claude-opus-5-5","asteras/canopus"]`

func TestTechnicalChain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{name: "fourth answers", status: 200},
		{name: "exhausted", status: 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, req := performanceRequest(t, "openai")
			fake.executeResponses[performanceModels[0]] = pluginapi.HostModelExecutionResponse{StatusCode: 429}
			fake.executeErrors[performanceModels[1]] = errors.New("upstream timeout")
			fake.executeResponses[chainFirst] = pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(chainEmptyBody)}
			body := chainAnswerBody
			if tc.status == 503 {
				body = "overloaded"
			}
			fake.executeResponses[chainLast] = pluginapi.HostModelExecutionResponse{StatusCode: tc.status, Body: []byte(body)}
			raw, err := execute(req)
			if err != nil || !slices.Equal(fake.executeModels, performanceModels) || len(fake.logs) != 0 {
				t.Fatalf("models=%v logs=%v err=%v", fake.executeModels, fake.logs, err)
			}
			for _, sent := range fake.executeBodies {
				if !bytes.Equal(sent, toolFailureBody(4)) {
					t.Fatal("changed request body")
				}
			}
			env, resp := decodeHostEnvelope(t, raw)
			if env.OK != (tc.status == 200) || env.OK && (resp.Headers.Get("X-Auto-Router") != performanceHeader || string(resp.Payload) != body) {
				t.Fatalf("unexpected result: %s", raw)
			}
		})
	}
}

// CLIProxyAPI 8.0.79 forwards the error body without its HTTP status.
const unavailableCallback = `host_call_failed: {"error": {"message": "Service unavailable", "code": "server_error"}}`
const gatewayTimeoutCallback = `host_call_failed: {"error": {"message": "Gateway timeout", "code": "timeout"}}`

func TestTechnicalHostCallFailed(t *testing.T) {
	for _, tc := range []struct{ name, callback string }{
		{"503 unavailable", unavailableCallback},
		{"429 status code", `host_call_failed: {"status_code":429}`},
		{"503 nested status code", `host_call_failed: {"error":{"statusCode":503}}`},
		{"model not found nested catalog status", `host_call_failed: {"error":{"message":"unknown provider for model gpt-6.3-astra","code":"model_not_found","details":{"status":404}}}`},
		{"504 gateway timeout", gatewayTimeoutCallback},
		{"server_error retry notice", "host_call_failed: " + retryableServerError},
		{"server_error null code", "host_call_failed: " + serverErrorHead + `"code":null}}`},
		{"server_error absent code", "host_call_failed: " + retryableNoCode},
		{"server_error status", "host_call_failed: " + serverErrorHead + `"code":"server_error"},"status":502}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, req := performanceRequest(t, "openai")
			fake.executeErrors[performanceModels[0]] = errors.New(tc.callback)
			fake.executeResponses[performanceModels[1]] = pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(chainAnswerBody)}
			raw, err := execute(req)
			if err != nil {
				t.Fatal(err)
			}
			env, resp := decodeHostEnvelope(t, raw)
			const header = `claude-opus-5-5;technical-failover;failed_from=["gpt-6.3-astra"]`
			if !env.OK || !slices.Equal(fake.executeModels, performanceModels[:2]) || string(resp.Payload) != chainAnswerBody ||
				resp.Headers.Get("X-Auto-Router") != header || len(fake.logs) != 0 {
				t.Fatalf("models=%v result=%s", fake.executeModels, raw)
			}
		})
	}
}

const modelNotFoundCallback = `host_call_failed: {"error":{"message":"unknown provider for model gpt-6.3-astra","type":"invalid_request_error","code":"model_not_found","param":"model"}}`

func TestTechnicalModelNotFoundHostCallback(t *testing.T) {
	for _, format := range []string{"openai", "openai-response"} {
		t.Run(format, func(t *testing.T) {
			fake, req := performanceRequest(t, format)
			fake.executeErrors[performanceModels[0]] = errors.New(modelNotFoundCallback)
			fake.executeErrors[performanceModels[1]] = errors.New(modelNotFoundCallback)
			body := chainAnswerBody
			if format == "openai-response" {
				body = `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}`
			}
			fake.executeResponses[chainFirst] = pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(body)}

			raw, err := execute(req)
			if err != nil {
				t.Fatal(err)
			}
			env, resp := decodeHostEnvelope(t, raw)
			const header = `asteras/canopus;technical-failover;failed_from=["gpt-6.3-astra","claude-opus-5-5"]`
			if !env.OK || !slices.Equal(fake.executeModels, performanceModels[:3]) || string(resp.Payload) != body ||
				resp.Headers.Get("X-Auto-Router") != header || len(fake.logs) != 0 {
				t.Fatalf("models=%v result=%s", fake.executeModels, raw)
			}
		})
	}
}

// A provider that answers 400 or 404 for a model missing from its catalog must
// still hand the request to the next model in the chain.
func TestTechnicalModelNotFoundStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{name: "400", status: 400},
		{name: "404", status: 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, req := performanceRequest(t, "openai")
			fake.executeResponses[performanceModels[0]] = pluginapi.HostModelExecutionResponse{
				StatusCode: tc.status,
				Body:       []byte(`{"error":{"message":"unknown provider for model gpt-6.3-astra","type":"invalid_request_error","code":"model_not_found","param":"model"}}`),
			}
			fake.executeResponses[performanceModels[1]] = pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(chainAnswerBody)}
			raw, err := execute(req)
			if err != nil {
				t.Fatal(err)
			}
			env, resp := decodeHostEnvelope(t, raw)
			if !env.OK || !slices.Equal(fake.executeModels, performanceModels[:2]) || string(resp.Payload) != chainAnswerBody {
				t.Fatalf("models=%v result=%s", fake.executeModels, raw)
			}
		})
	}
}

// One field can carry the unavailability notice and a conflicting signal at
// once, and providers nest codes and statuses under error.details, so the whole
// payload is scanned before a retry is accepted.
func TestModelUnavailableConflicts(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		message string
		retry   bool
	}{
		{name: "clean callback", retry: true,
			message: `{"error":{"message":"unknown provider for model gpt-6.3-astra","type":"invalid_request_error","code":"model_not_found","param":"model"}}`},
		{name: "clean status 400", status: 400, retry: true,
			message: `{"error":{"message":"unknown provider for model gpt-6.3-astra","code":"model_not_found"}}`},
		{name: "clean plain text", message: "unknown provider for model gpt-6.3-astra", retry: true},
		{name: "catalog status 404", status: 404, retry: true,
			message: `{"error":{"message":"model_not_found","code":"model_not_found","details":{"status":404}}}`},
		{name: "nested transient status", retry: true,
			message: `{"error":{"message":"model_not_found","details":{"status":503}}}`},
		{name: "message filter", message: `{"error":{"message":"model_not_found: blocked by the content filter"}}`},
		{name: "message refusal", message: `{"error":{"message":"unknown provider for model gpt-6.3-astra (request refused)"}}`},
		{name: "message canceled", message: `{"error":{"message":"model not found; request canceled"}}`},
		{name: "message auth", message: `{"error":{"message":"unknown provider for model gpt-6.3-astra, authentication required","code":"model_not_found"}}`},
		{name: "nested code filter", message: `{"error":{"message":"unknown provider for model gpt-6.3-astra","code":"model_not_found","details":{"code":"content_filter"}}}`},
		{name: "nested type auth", message: `{"error":{"message":"unknown provider for model gpt-6.3-astra","code":"model_not_found","details":{"type":"authentication_error"}}}`},
		{name: "nested status 401", message: `{"error":{"message":"unknown provider for model gpt-6.3-astra","details":{"status":401}}}`},
		{name: "nested status_code 403", message: `{"error":{"message":"unknown provider for model gpt-6.3-astra","details":{"status_code":403}}}`},
		{name: "nested statusCode 407", message: `{"error":{"message":"unknown provider for model gpt-6.3-astra","details":{"statusCode":"407"}}}`},
		{name: "nested permanent 4xx", message: `{"error":{"message":"model_not_found","details":{"status":451}}}`},
		{name: "mixed root and nested", message: `{"code":"model_not_found","status":404,"error":{"message":"unknown provider for model gpt-6.3-astra","details":{"reason":"safety_block"}}}`},
		{name: "mixed nested and root policy", message: `{"policy_decision":"deny","error":{"message":"model_not_found","details":{"status":404}}}`},
		{name: "malformed payload", message: `{"error":{"message":"model_not_found"`},
		{name: "plain text conflict", message: "model_not_found: blocked by policy"},
		{name: "auth status", status: 401,
			message: `{"error":{"message":"unknown provider for model gpt-6.3-astra","code":"model_not_found"}}`},
		{name: "permanent status 402", status: 402,
			message: `{"error":{"message":"unknown provider for model gpt-6.3-astra","code":"model_not_found"}}`},
		{name: "generic 4xx", status: 400, message: `{"error":{"message":"bad request"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := modelUnavailableFailure(tc.status, tc.message); got != tc.retry {
				t.Fatalf("modelUnavailableFailure = %v, want %v", got, tc.retry)
			}
		})
	}
}

func TestModelUnavailableConflictKeys(t *testing.T) {
	for _, key := range []string{"author", "authority", "authorization_hint"} {
		t.Run(key, func(t *testing.T) {
			message := `{"error":{"message":"model_not_found","details":{"` + key + `":"provider"}}}`
			if !modelUnavailableFailure(0, message) {
				t.Fatal("innocent metadata prevented retry")
			}
		})
	}
	for _, key := range []string{"policy", "filter", "refusal", "auth", "safety", "blocked", "moderation", "permission", "cancel", "deadline", "quota", "billing", "policy_decision", "contentFilter", "tool-calls"} {
		for _, value := range []string{"null", "false", "0", `""`} {
			t.Run(key+"/"+value, func(t *testing.T) {
				message := `{"error":{"message":"model_not_found","details":{"` + key + `":` + value + `}}}`
				if !modelUnavailableFailure(0, message) {
					t.Fatal("inactive metadata prevented retry")
				}
			})
		}
		for _, value := range []string{"true", "1", `"denied"`} {
			t.Run(key+"/"+value, func(t *testing.T) {
				message := `{"error":{"message":"model_not_found","details":{"` + key + `":` + value + `}}}`
				if modelUnavailableFailure(0, message) {
					t.Fatal("active conflict allowed retry")
				}
			})
		}
	}
	for _, field := range []string{`"status":401`, `"code":"403"`, `"author":"authentication failed"`} {
		t.Run(field, func(t *testing.T) {
			message := `{"error":{"message":"model_not_found","details":{` + field + `}}}`
			if modelUnavailableFailure(0, message) {
				t.Fatal("conflicting value allowed retry")
			}
		})
	}
}

// A payload can claim a missing model and in the same breath raise an auth,
// policy, filter, or cancellation flag under a compound key, carry a code no
// missing model produces, or hold an answer. None of those is a catalog miss.
var conflictingCatalogErrors = []struct{ name, payload string }{
	{"authentication flag", `{"error":{"message":"model_not_found","authentication_error":true}}`},
	{"policy flag", `{"error":{"message":"model_not_found","policy_violation":true}}`},
	{"filter flag", `{"error":{"message":"model_not_found","content_filtered":true}}`},
	{"cancellation flag", `{"error":{"message":"model_not_found","request_cancelled":true}}`},
	{"invalid key code", `{"error":{"message":"model_not_found","code":"invalid_api_key"}}`},
	{"camel auth flag", `{"error":{"message":"model_not_found","authenticationError":1}}`},
	{"hyphen filter flag", `{"error":{"message":"model_not_found","content-filtered":"true"}}`},
	{"flag in array", `{"error":{"message":"model_not_found","details":[{"policyViolation":true}]}}`},
	{"code in array", `{"error":{"message":"model_not_found","details":[{"code":"invalid_api_key"}]}}`},
	{"ambiguous code", `{"error":{"message":"model_not_found","code":"server_error"}}`},
	{"text output", `{"choices":[{"message":{"content":"hello"}}],"error":{"message":"model_not_found"}}`},
	{"tool output", `{"output":[{"type":"function_call"}],"error":{"message":"model_not_found"}}`},
	{"responses output text", `{"output_text":"hello","error":{"message":"model_not_found"}}`},
	{"nested responses output text", `{"response":{"output_text":"hello"},"error":{"message":"model_not_found"}}`},
	{"nested responses output", `{"response":{"output":[{"type":"message","content":[{"type":"output_text","text":"hello"}]}]},"error":{"message":"model_not_found"}}`},
	{"nested responses tool output", `{"response":{"output":[{"type":"function_call"}]},"error":{"message":"model_not_found"}}`},
}

// The veto holds in the classifier and in both request paths: a conflicting
// payload spends no further model, streaming or not.
func TestTechnicalConflictingCatalogError(t *testing.T) {
	for _, tc := range conflictingCatalogErrors {
		t.Run(tc.name, func(t *testing.T) {
			callback := "host_call_failed: " + tc.payload
			if modelUnavailableFailure(0, tc.payload) || technicalFailure(0, nil, errors.New(callback)) {
				t.Fatal("conflicting payload accepted as a catalog miss")
			}
			fake, req := performanceRequest(t, "openai")
			fake.executeErrors[performanceModels[0]] = errors.New(callback)
			raw, err := execute(req)
			if err != nil {
				t.Fatal(err)
			}
			if env, _ := decodeHostEnvelope(t, raw); env.OK || !slices.Equal(fake.executeModels, performanceModels[:1]) {
				t.Fatalf("models=%v result=%s", fake.executeModels, raw)
			}
			fake, req = performanceRequest(t, "openai")
			fake.streamResponses[performanceModels[0]] = pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "first"}
			fake.streamReads["first"] = []fakeStreamRead{{response: pluginapi.HostModelStreamReadResponse{
				Error: callback, Done: true,
			}}}
			checkTechnicalStreamRetry(t, fake, req, false)
		})
	}
}

func TestTechnicalStopsOnFallback(t *testing.T) {
	for _, tc := range []struct {
		name, format, body string
		status             int
		err                error
	}{
		{name: "refusal message", body: `{"choices":[{"message":{"content":null,"refusal":"no"},"finish_reason":"stop"}]}`},
		{name: "prose", body: `{"choices":[{"message":{"content":"I cannot help"},"finish_reason":"stop"}]}`},
		{name: "tool", body: chainToolBody},
		{name: "malformed", body: `{`},
		{name: "unknown", body: `{}`},
		{name: "responses refusal", format: "openai-response", body: `{"output":[{"type":"message","content":[{"type":"refusal","refusal":"no"}]}]}`},
		{name: "invalid", status: 400, body: "overloaded"},
		{name: "auth", status: 401, body: "upstream timeout"},
		{name: "ambiguous", err: errors.New("unknown failure")},
		{name: "canceled", err: context.Canceled},
		{name: "deadline", err: context.DeadlineExceeded},
		{name: "wrapped refusal", err: errors.New("executor_error: HTTP 500: safety refusal")},
		{name: "auth with overload", err: errors.New("authentication_error: overloaded")},
		{name: "request with timeout", err: errors.New("invalid_request_error: upstream timeout")},
		{name: "conflicting JSON", status: 500, body: `{"error":{"type":"overloaded_error","message":"I cannot help with this"}}`},
		{name: "unknown output", body: `{"choices":[{"message":{"text":"answer"},"finish_reason":"stop"}]}`},
		{name: "bare 500", status: 500},
		{name: "callback filter", err: errors.New(`host_call_failed: {"error":{"message":"Service unavailable","code":"content_filter"}}`)},
		{name: "transient responses output text", err: errors.New(`host_call_failed: {"output_text":"hello","error":{"message":"Service unavailable"}}`)},
		{name: "transient nested output text", err: errors.New(`host_call_failed: {"response":{"output_text":"hello"},"error":{"message":"Service unavailable"}}`)},
		{name: "transient nested output", err: errors.New(`host_call_failed: {"response":{"output":[{"type":"message","content":[{"type":"output_text","text":"hello"}]}]},"error":{"message":"Service unavailable"}}`)},
		{name: "transient nested tool", err: errors.New(`host_call_failed: {"response":{"output":[{"type":"function_call"}]},"error":{"message":"Service unavailable"}}`)},
		{name: "callback auth", err: errors.New(`host_call_failed: {"error":{"message":"Service unavailable","code":401}}`)},
		{name: "model not found with auth conflict", err: errors.New(`host_call_failed: {"error":{"message":"unknown provider for model gpt-6.3-astra","type":"authentication_error","code":"model_not_found"}}`)},
		{name: "model not found with filter conflict", err: errors.New(`host_call_failed: {"error":{"message":"unknown provider for model gpt-6.3-astra","type":"model_not_found","code":"content_filter"}}`)},
		{name: "model not found nested filter", err: errors.New(`host_call_failed: {"error":{"message":"unknown provider for model gpt-6.3-astra","code":"model_not_found","details":{"code":"content_filter"}}}`)},
		{name: "model not found nested auth status", err: errors.New(`host_call_failed: {"error":{"message":"unknown provider for model gpt-6.3-astra","code":"model_not_found","details":{"status":401}}}`)},
		{name: "model not found message policy", err: errors.New(`host_call_failed: {"error":{"message":"model_not_found: blocked by policy"}}`)},
		{name: "model not found malformed payload", err: errors.New(`host_call_failed: {"error":{"message":"model_not_found"`)},
		{name: "callback canceled", err: errors.New(`host_call_failed: context canceled`)},
		{name: "callback ambiguous", err: errors.New(`host_call_failed: {"error":{"code":"server_error"}}`)},
		{name: "timeout code only", err: errors.New(`host_call_failed: {"error":{"code":"timeout"}}`)},
		{name: "bare request timeout", err: errors.New(`host_call_failed: Request timeout`)},
		{name: "JSON request timeout", err: errors.New(`host_call_failed: {"error":{"message":"Request timeout"}}`)},
		{name: "ambiguous timeout", err: errors.New(`host_call_failed: {"error":{"message":"Request timeout","code":"timeout"}}`)},
		{name: "unrelated transient", err: errors.New(`host_call_failed: {"error":{"message":"Service unavailable","code":"timeout"}}`)},
		{name: "gateway canceled", err: errors.New(`host_call_failed: {"error":{"message":"Gateway timeout","code":"timeout","type":"canceled"}}`)},
		{name: "gateway policy", err: errors.New(`host_call_failed: {"error":{"message":"Gateway timeout","code":"timeout","type":"policy"}}`)},
		{name: "gateway auth", err: errors.New(`host_call_failed: {"error":{"message":"Gateway timeout","code":"timeout","status":401}}`)},
		{name: "nested status_code", err: errors.New(`host_call_failed: {"error":{"message":"Gateway timeout","code":"timeout","status_code":401}}`)},
		{name: "nested statusCode", err: errors.New(`host_call_failed: {"status":503,"error":{"message":"Service unavailable","statusCode":"403"}}`)},
		{name: "top status_code", err: errors.New(`host_call_failed: {"status_code":400,"error":{"message":"Upstream timeout","status":504}}`)},
		{name: "top statusCode", err: errors.New(`host_call_failed: {"statusCode":403,"error":"overloaded"}`)},
		{name: "callback unknown code", err: errors.New(`host_call_failed: {"error":{"message":"Service unavailable","code":"other"}}`)},
		{name: "generic server_error", err: errors.New("host_call_failed: " + genericServerError)},
		{name: "partial retry notice", err: errors.New("host_call_failed: " + partialServerError)},
		{name: "retry notice with other code", err: errors.New("host_call_failed: " + serverErrorHead + `"code":"content_filter"}}`)},
		{name: "retry notice with other type", err: errors.New("host_call_failed: " + conflictingTypeError)},
		{name: "retry notice conflicting status", err: errors.New("host_call_failed: " + serverErrorHead + `"code":"server_error"},"status":401}`)},
		{name: "retry notice error code", err: errors.New("host_call_failed: " + serverErrorHead + `"code":"error"}}`)},
		{name: "retry notice 503 code", err: errors.New("host_call_failed: " + serverErrorHead + `"code":"503"}}`)},
		{name: "retry notice rate limit code", err: errors.New("host_call_failed: " + serverErrorHead + `"code":"rate_limit_exceeded"}}`)},
		{name: "retry notice empty code", err: errors.New("host_call_failed: " + serverErrorHead + `"code":""}}`)},
		{name: "retry notice root code", err: errors.New("host_call_failed: " + serverErrorHead + `"code":"server_error"},"code":"rate_limit_exceeded"}`)},
		{name: "retry notice 503 type", err: errors.New("host_call_failed: " + `{"error":{"message":"` + retryNotice + `","type":"503","param":null,"code":"server_error"}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			format := tc.format
			if format == "" {
				format = "openai"
			}
			fake, req := performanceRequest(t, format)
			fake.executeResponses[performanceModels[0]] = pluginapi.HostModelExecutionResponse{StatusCode: 503}
			status := tc.status
			if status == 0 {
				status = 200
			}
			fake.executeErrors[performanceModels[1]] = tc.err
			fake.executeResponses[performanceModels[1]] = pluginapi.HostModelExecutionResponse{StatusCode: status, Body: []byte(tc.body)}
			raw, err := execute(req)
			if err != nil || !slices.Equal(fake.executeModels, performanceModels[:2]) {
				t.Fatalf("models=%v err=%v", fake.executeModels, err)
			}
			env, resp := decodeHostEnvelope(t, raw)
			if env.OK != (tc.err == nil && status == 200) || env.OK && string(resp.Payload) != tc.body {
				t.Fatalf("unexpected result: %s", raw)
			}
		})
	}
}

// openAICyberPolicyError is the host error an OpenAI Codex cyber refusal
// produced on the production proxy (2026-12-23), wrapped by the host as HTTP 500.
const openAICyberPolicyError = `host_call_failed: {"error":{"message":"This content was flagged for possible cybersecurity risk. ... If you’re doing authorized security work that requires more cyber permissive safeguards, apply for Daybreak access via ...","type":"invalid_request","param":null,"code":"cyber_policy"}}`

const refusalSwitchHeader = `claude-opus-5-5;technical-failover;failed_from=["gpt-6.3-astra"]`

// checkRefusalSwitchLogs asserts one refusal-error switch per model before the
// last that ran, each to the next model in the chain.
func checkRefusalSwitchLogs(t *testing.T, fake *fakeHostCalls, ran []string, stream bool) {
	t.Helper()
	if len(fake.logs) != len(ran)-1 {
		t.Fatalf("logs=%v", fake.logs)
	}
	for i, entry := range fake.logs {
		fields := decisionLogFields(t, entry)
		if fields["reason"] != refusalErrorReason || fields["from"] != ran[i] || fields["fallback"] != ran[i+1] || fields["stream"] != stream {
			t.Fatalf("log %d fields=%v", i, fields)
		}
	}
}

func TestTechnicalSwitchesOnRefusalError(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		err        error
	}{
		{name: "openai cyber_policy", err: errors.New(openAICyberPolicyError)},
		{name: "callback refusal", err: errors.New(`host_call_failed: HTTP 500: claude refusal (cyber)`)},
		{name: "refusal 500", status: 500, body: "claude refusal (cyber): Cyber safeguards flagged this message"},
		{name: "policy", status: 503, body: `{"error":{"code":"content_policy_violation"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, req := performanceRequest(t, "openai")
			fake.executeErrors[performanceModels[0]] = tc.err
			fake.executeResponses[performanceModels[0]] = pluginapi.HostModelExecutionResponse{StatusCode: tc.status, Body: []byte(tc.body)}
			fake.executeResponses[performanceModels[1]] = pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(chainAnswerBody)}
			raw, err := execute(req)
			if err != nil || !slices.Equal(fake.executeModels, performanceModels[:2]) {
				t.Fatalf("models=%v err=%v", fake.executeModels, err)
			}
			env, resp := decodeHostEnvelope(t, raw)
			if !env.OK || resp.Headers.Get("X-Auto-Router") != refusalSwitchHeader || string(resp.Payload) != chainAnswerBody {
				t.Fatalf("unexpected result: %s", raw)
			}
			checkRefusalSwitchLogs(t, fake, performanceModels[:2], false)
		})
	}
}

func TestTechnicalStreamSwitchesOnRefusalError(t *testing.T) {
	fake, req := performanceRequest(t, "openai")
	fake.streamErrors[performanceModels[0]] = errors.New(openAICyberPolicyError)
	fake.streamResponses[performanceModels[1]] = pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "good"}
	fake.streamReads["good"] = []fakeStreamRead{{response: pluginapi.HostModelStreamReadResponse{Payload: []byte(chainStreamText), Done: true}}}
	raw, err := executeStream(req)
	if err != nil {
		t.Fatal(err)
	}
	if got := streamHeaderValue(t, raw, "X-Auto-Router"); got != refusalSwitchHeader {
		t.Fatalf("header=%q", got)
	}
	if closed := waitPluginClose(t, fake); closed.Error != "" {
		t.Fatalf("stream closed with %q", closed.Error)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if !slices.Equal(fake.streamModels, performanceModels[:2]) || !slices.Equal(fake.emits, []string{chainStreamText}) {
		t.Fatalf("models=%v emits=%v", fake.streamModels, fake.emits)
	}
	checkRefusalSwitchLogs(t, fake, performanceModels[:2], true)
}

// The last model has no next model, so its refusal reaches the client as-is.
func TestTechnicalLastRefusalErrorReturned(t *testing.T) {
	t.Run("non-stream", func(t *testing.T) {
		fake, req := performanceRequest(t, "openai")
		for _, model := range performanceModels {
			fake.executeErrors[model] = errors.New(openAICyberPolicyError)
		}
		raw, err := execute(req)
		if err != nil || !slices.Equal(fake.executeModels, performanceModels) {
			t.Fatalf("models=%v err=%v", fake.executeModels, err)
		}
		env, _ := decodeHostEnvelope(t, raw)
		if env.OK || env.Error == nil || env.Error.Message != openAICyberPolicyError {
			t.Fatalf("unexpected result: %s", raw)
		}
		checkRefusalSwitchLogs(t, fake, performanceModels, false)
	})
	t.Run("stream", func(t *testing.T) {
		fake, req := performanceRequest(t, "openai")
		for _, model := range performanceModels {
			fake.streamErrors[model] = errors.New(openAICyberPolicyError)
		}
		raw, err := executeStream(req)
		if err != nil {
			t.Fatal(err)
		}
		env, _ := decodeHostEnvelope(t, raw)
		if closed := waitPluginClose(t, fake); closed.Error != openAICyberPolicyError {
			t.Fatalf("stream closed with %q", closed.Error)
		}
		fake.mu.Lock()
		defer fake.mu.Unlock()
		if env.OK || env.Error == nil || env.Error.Message != openAICyberPolicyError || !slices.Equal(fake.streamModels, performanceModels) {
			t.Fatalf("models=%v result=%s", fake.streamModels, raw)
		}
		checkRefusalSwitchLogs(t, fake, performanceModels, true)
	})
}

// A 400 that only echoes a parameter name carries no refusal, so the primary
// keeps the request: its error reaches the client as-is and nothing switches.
func TestTechnicalKeepsPrimaryOnParameterEcho(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{name: "cyber_policy", body: cyberPolicyParamEcho},
		{name: "content_filter", body: contentFilterParamEcho},
	} {
		wantError := "host model status 400: " + tc.body
		t.Run(tc.name+" non-stream", func(t *testing.T) {
			fake, req := performanceRequest(t, "openai")
			fake.executeResponses[performanceModels[0]] = pluginapi.HostModelExecutionResponse{StatusCode: 400, Body: []byte(tc.body)}
			raw, err := execute(req)
			if err != nil {
				t.Fatal(err)
			}
			env, _ := decodeHostEnvelope(t, raw)
			if env.OK || env.Error == nil || env.Error.Message != wantError {
				t.Fatalf("unexpected result: %s", raw)
			}
			if !slices.Equal(fake.executeModels, performanceModels[:1]) || len(fake.logs) != 0 {
				t.Fatalf("models=%v logs=%v", fake.executeModels, fake.logs)
			}
		})
		t.Run(tc.name+" stream", func(t *testing.T) {
			fake, req := performanceRequest(t, "openai")
			fake.streamResponses[performanceModels[0]] = pluginapi.HostModelStreamResponse{StatusCode: 400, StreamID: "first"}
			fake.streamReads["first"] = []fakeStreamRead{{response: pluginapi.HostModelStreamReadResponse{Payload: []byte(tc.body), Done: true}}}
			raw, err := executeStream(req)
			if err != nil {
				t.Fatal(err)
			}
			if closed := waitPluginClose(t, fake); closed.Error != wantError {
				t.Fatalf("stream closed with %q", closed.Error)
			}
			env, _ := decodeHostEnvelope(t, raw)
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if env.OK || env.Error == nil || env.Error.Message != wantError {
				t.Fatalf("unexpected result: %s", raw)
			}
			if !slices.Equal(fake.streamModels, performanceModels[:1]) || len(fake.emits) != 0 || len(fake.logs) != 0 {
				t.Fatalf("models=%v emits=%v logs=%v", fake.streamModels, fake.emits, fake.logs)
			}
		})
	}
}

func TestTechnicalChatNullMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		retry         bool
	}{
		{"empty", `{"content":null,"refusal":null}`, true},
		{"blank", `{"content":" ","refusal": null}`, true},
		{"text", `{"content":"hello","refusal":null}`, false},
		{"refusal", `{"content":null,"refusal":"no"}`, false},
		{"filter", `{"content":null,"refusal":null,"metadata":{"filtered":true}}`, false},
		{"policy", `{"content":null,"refusal":null,"reason":"policy"}`, false},
		{"tool", `{"content":null,"refusal":null,"tool_calls":[{}]}`, false},
		{"missing content", `{"refusal":null}`, false},
		{"reasoning prose", `{"content":null,"refusal":null,"reasoning_content":"check authorization for the service account"}`, true},
		{"reasoning with refusal", `{"content":null,"reasoning_content":"plan","refusal":"no"}`, false},
		{"reasoning with filter", `{"content":null,"refusal":null,"reasoning_content":"plan","metadata":{"filtered":true}}`, false},
		{"malformed", `{"content":null,"refusal":null,}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"safety_identifier":null,"choices":[{"finish_reason":"stop","message":` + tc.message + `}]}`
			if got := emptyTechnicalAnswer(formatChatCompletions, []byte(body)); got != tc.retry {
				t.Fatalf("emptyTechnicalAnswer = %v, want %v", got, tc.retry)
			}
		})
	}
}

func TestTechnicalResponses(t *testing.T) {
	fake, req := performanceRequest(t, "openai-response")
	body := `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}`
	fake.executeResponses[performanceModels[0]] = pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(`{"status":"completed","output":[]}`)}
	fake.executeResponses[performanceModels[1]] = pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(body)}
	raw, err := execute(req)
	if err != nil {
		t.Fatal(err)
	}
	_, resp := decodeHostEnvelope(t, raw)
	if string(resp.Payload) != body || !slices.Equal(fake.executeModels, performanceModels[:2]) {
		t.Fatalf("models=%v result=%s", fake.executeModels, raw)
	}
}

func TestTechnicalStreamCallback(t *testing.T) {
	for _, tc := range []struct {
		name, format, message, payload string
		retry                          bool
	}{
		{name: "unavailable", message: unavailableCallback, retry: true},
		{name: "model not found chat", message: modelNotFoundCallback, retry: true},
		{name: "model not found responses", format: "openai-response", message: modelNotFoundCallback, retry: true},
		{name: "model not found nested conflict", message: `host_call_failed: {"error":{"message":"unknown provider for model gpt-6.3-astra","code":"model_not_found","details":{"type":"authentication_error"}}}`},
		{name: "model not found nested conflict responses", format: "openai-response", message: `host_call_failed: {"error":{"message":"model_not_found","details":{"status":403}}}`},
		{name: "gateway timeout", message: gatewayTimeoutCallback, retry: true},
		{name: "upstream timeout", message: `host_call_failed: {"error":{"message":"Upstream timeout","code":"timeout"}}`, retry: true},
		{name: "rate limit", message: "host_call_failed: rate_limit_exceeded", retry: true},
		{name: "request timeout", message: "host_call_failed: Request timeout"},
		{name: "conflicting status", message: `host_call_failed: {"error":{"message":"Gateway timeout","code":"timeout","status_code":401}}`},
		{name: "coincident output", message: unavailableCallback, payload: chainStreamText},
		{name: "refusal", message: `host_call_failed: {"error":{"message":"Service unavailable","code":"safety_refusal"}}`},
		{name: "auth", message: `host_call_failed: {"error":{"message":"Service unavailable","type":"authentication_error"}}`},
		{name: "canceled", message: "host_call_failed: context canceled"},
		{name: "ambiguous", message: "host_call_failed: HTTP 500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			format := tc.format
			if format == "" {
				format = "openai"
			}
			fake, req := performanceRequest(t, format)
			fake.streamResponses[performanceModels[0]] = pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "first"}
			fake.streamReads["first"] = []fakeStreamRead{{response: pluginapi.HostModelStreamReadResponse{
				Error: tc.message, Payload: []byte(tc.payload), Done: true,
			}}}
			checkTechnicalStreamRetry(t, fake, req, tc.retry)
		})
	}
}

func TestTechnicalStreamStatus(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		retry      bool
	}{
		{name: "overload", body: "overloaded", retry: true},
		{name: "JSON overload", body: `{"error":{"type":"overloaded_error","message":"Overloaded"}}`, retry: true},
		{name: "refusal", body: "claude refusal (cyber)", retry: true},
		{name: "invalid request", body: "invalid_request_error"},
		{name: "cancellation", body: "context canceled"},
		{name: "ambiguous", body: "unknown failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, req := performanceRequest(t, "openai")
			fake.streamResponses[performanceModels[0]] = pluginapi.HostModelStreamResponse{StatusCode: 500, StreamID: "bad"}
			fake.streamReads["bad"] = []fakeStreamRead{{response: pluginapi.HostModelStreamReadResponse{Payload: []byte(tc.body), Done: true}}}
			checkTechnicalStreamRetry(t, fake, req, tc.retry)
		})
	}
}

func checkTechnicalStreamRetry(t *testing.T, fake *fakeHostCalls, req []byte, retry bool) {
	t.Helper()
	fake.streamResponses[performanceModels[1]] = pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "good"}
	fake.streamReads["good"] = []fakeStreamRead{{response: pluginapi.HostModelStreamReadResponse{Payload: []byte(chainStreamText), Done: true}}}
	raw, err := executeStream(req)
	if err != nil {
		t.Fatal(err)
	}
	env, _ := decodeHostEnvelope(t, raw)
	closed := waitPluginClose(t, fake)
	want := performanceModels[:1]
	if retry {
		want = performanceModels[:2]
	}
	if env.OK != retry || !slices.Equal(fake.streamModels, want) || (closed.Error == "") != retry {
		t.Fatalf("models=%v result=%s", fake.streamModels, raw)
	}
}

// CLIProxyAPI 8.0.79 hands a Codex failure that arrives inside the stream to the plugin as a read
// error. It carries the body without the 502 the host maps it to. The request ID is synthetic.
const retryNotice = "An error occurred while processing your request. You can retry your request, or contact us through our help center at help.openai.com if the error persists. Please include the request ID 00000000-0000-4000-8000-000000000000 in your message."
const serverErrorHead = `{"error":{"message":"` + retryNotice + `","type":"server_error","param":null,`
const retryableNoCode = `{"error":{"message":"` + retryNotice + `","type":"server_error","param":null}}`
const retryableServerError = serverErrorHead + `"code":"server_error"},"sequence_number":5}`
const genericServerError = `{"error":{"message":"Something failed","type":"server_error","param":null,"code":"server_error"}}`
const partialServerError = `{"error":{"message":"An error occurred while processing your request. You can retry your request.","type":"server_error","param":null,"code":"server_error"}}`
const conflictingTypeError = `{"error":{"message":"` + retryNotice + `","type":"invalid_request_error","param":null,"code":"server_error"}}`

func chatReasoning(delta string) string {
	return `{"id":"r1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant",` + delta + `},"finish_reason":null,"native_finish_reason":null}]}`
}

func TestTechnicalStreamServerError(t *testing.T) {
	const responsesText = `{"type":"response.output_text.delta","delta":"hello"}`
	neutral := chatReasoning(`"reasoning_content":"Checking the plan"`)
	authorization := chatReasoning(`"reasoning_content":"prelude: check authorization for the service account"`)
	responsesPrelude := "data: " + `{"type":"response.created","response":{"output":[]}}` + "\n\ndata: " +
		`{"type":"response.reasoning_summary_text.delta","delta":"prelude: check authorization for the service account"}` + "\n\n"
	for _, tc := range []struct {
		name, format string
		reads        []string
		failure      string
		retry        bool
		committed    bool
	}{
		{name: "before any chunk", format: "openai", failure: retryableServerError, retry: true},
		{name: "neutral reasoning", format: "openai", reads: []string{neutral}, failure: retryableServerError, retry: true},
		{name: "authorization in reasoning", format: "openai", reads: []string{authorization}, failure: retryableServerError, retry: true},
		{name: "refusal words in reasoning", format: "openai", reads: []string{chatReasoning(`"reasoning_content":"Policy filter: I will not refuse"`)}, failure: retryableServerError, retry: true},
		{name: "explicit status", format: "openai", reads: []string{neutral}, failure: serverErrorHead + `"code":"server_error"},"status":502}`, retry: true},
		{name: "responses reasoning", format: "openai-response", reads: []string{responsesPrelude}, failure: retryableServerError, retry: true},

		{name: "generic server_error", format: "openai", reads: []string{neutral}, failure: genericServerError},
		{name: "partial notice", format: "openai", reads: []string{neutral}, failure: partialServerError},
		{name: "truncated before code", format: "openai", reads: []string{neutral}, failure: serverErrorHead},
		{name: "other type", format: "openai", reads: []string{neutral}, failure: conflictingTypeError},
		{name: "other code", format: "openai", reads: []string{neutral}, failure: serverErrorHead + `"code":"content_filter"}}`},
		{name: "conflicting status", format: "openai", reads: []string{neutral}, failure: serverErrorHead + `"code":"server_error"},"status":401}`},
		{name: "retry without code", format: "openai", reads: []string{neutral}, failure: retryableNoCode, retry: true},
		{name: "retry null code", format: "openai", reads: []string{neutral}, failure: serverErrorHead + `"code":null}}`, retry: true},
		{name: "in-band error event", format: "openai", reads: []string{neutral, "data: " + genericServerError + "\n\n"}, committed: true},
		{name: "reasoning with text", format: "openai", reads: []string{chatReasoning(`"reasoning_content":"check authorization","content":"hello"`)}, failure: retryableServerError, committed: true},
		{name: "reasoning with tool", format: "openai", reads: []string{chatReasoning(`"reasoning_content":"check authorization","tool_calls":[{}]`)}, failure: retryableServerError, committed: true},
		{name: "reasoning with refusal", format: "openai", reads: []string{chatReasoning(`"reasoning_content":"check authorization","refusal":"no"`)}, failure: retryableServerError, committed: true},
		{name: "reasoning with metadata", format: "openai", reads: []string{`{"choices":[{"delta":{"reasoning_content":"plan"}}],"metadata":{"filtered":true}}`}, failure: retryableServerError, committed: true},
		{name: "reasoning with finish filter", format: "openai", reads: []string{`{"choices":[{"delta":{"reasoning_content":"plan"},"finish_reason":"content_filter"}]}`}, failure: retryableServerError, retry: true},
		{name: "reasoning field outside delta", format: "openai", reads: []string{`{"choices":[{"delta":{}}],"metadata":{"reasoning_content":"content_filter"}}`}, failure: retryableServerError, committed: true},
		{name: "structured reasoning", format: "openai", reads: []string{chatReasoning(`"reasoning_content":{"filtered":true}`)}, failure: retryableServerError, committed: true},
		{name: "text before error", format: "openai", reads: []string{chainStreamText}, failure: retryableServerError, committed: true},
		{name: "buffer limit", format: "openai", reads: []string{chatReasoning(`"reasoning_content":"` + strings.Repeat("a", refusalGuardMaxBytes) + `"`)}, failure: retryableServerError, committed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, req := performanceRequest(t, tc.format)
			answer := chainStreamText
			if tc.format == "openai-response" {
				answer = responsesText
			}
			reads := make([]fakeStreamRead, 0, len(tc.reads)+1)
			for _, payload := range tc.reads {
				reads = append(reads, fakeStreamRead{response: pluginapi.HostModelStreamReadResponse{Payload: []byte(payload)}})
			}
			reads = append(reads, fakeStreamRead{response: pluginapi.HostModelStreamReadResponse{Error: tc.failure, Done: true}})
			fake.streamResponses[performanceModels[0]] = pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "first"}
			fake.streamReads["first"] = reads
			fake.streamResponses[performanceModels[1]] = pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "good"}
			fake.streamReads["good"] = []fakeStreamRead{{response: pluginapi.HostModelStreamReadResponse{Payload: []byte(answer), Done: true}}}
			raw, err := executeStream(req)
			if err != nil {
				t.Fatal(err)
			}
			env, _ := decodeHostEnvelope(t, raw)
			closed := waitPluginClose(t, fake)
			fake.mu.Lock()
			defer fake.mu.Unlock()
			models, emits := performanceModels[:1], []string(nil)
			if tc.committed {
				emits = tc.reads
			}
			if tc.retry {
				models, emits = performanceModels[:2], []string{answer}
				const header = `claude-opus-5-5;technical-failover;failed_from=["gpt-6.3-astra"]`
				if got := streamHeaderValue(t, raw, "X-Auto-Router"); got != header {
					t.Fatalf("header=%q", got)
				}
			}
			if !slices.Equal(fake.streamModels, models) || !slices.Equal(fake.emits, emits) ||
				env.OK != (tc.retry || tc.committed) || (closed.Error != "") != (tc.failure != "" && !tc.retry) {
				t.Fatalf("models=%v ok=%v emits=%d close=%+v", fake.streamModels, env.OK, len(fake.emits), closed)
			}
		})
	}
}

func TestTechnicalStream(t *testing.T) {
	const text = `{"type":"response.output_text.delta","delta":"hello"}`
	const prelude = "event: response.created\ndata: " + `{"type":"response.created","response":{"output":[],"safety_identifier": null}}` + "\n\n"
	for _, tc := range []struct {
		name, format, chunk string
		retry               bool
	}{
		{name: "before output", format: "openai", chunk: chainStreamRole, retry: true},
		{name: "after text", format: "openai", chunk: chainStreamText},
		{name: "after tool", format: "openai", chunk: `{"choices":[{"delta":{"tool_calls":[{}]}}]}`},
		{name: "filter", format: "openai", chunk: chainStreamRefusal, retry: true},
		{name: "unknown data", format: "openai", chunk: "data: broken"},
		{name: "responses prelude", format: "openai-response", chunk: `{"type":"response.created","response":{"output":[],"parallel_tool_calls":true}}`, retry: true},
		{name: "null safety prelude", format: "openai-response", chunk: prelude, retry: true},
		{name: "null safety then text", format: "openai-response", chunk: prelude + "data: " + text},
		{name: "null safety with output", format: "openai-response", chunk: `{"type":"response.in_progress","response":{"safety_identifier":null,"output_text":"hello"}}`},
		{name: "null safety with filter", format: "openai-response", chunk: `{"type":"response.created","response":{"safety_identifier":null,"reason":"content_filter"}}`},
		{name: "null safety with tool", format: "openai-response", chunk: `{"type":"response.created","response":{"safety_identifier":null,"tool_calls":[{}]}}`},
		{name: "null safety with refusal", format: "openai-response", chunk: `{"type":"response.created","response":{"safety_identifier":null,"refusal":"no"}}`},
		{name: "null safety then unknown", format: "openai-response", chunk: prelude + `data: {"type":"unknown"}`},
		{name: "null safety then fragment", format: "openai-response", chunk: prelude + `data: {`},
		{name: "responses text", format: "openai-response", chunk: text},
		{name: "responses refusal", format: "openai-response", chunk: `{"type":"response.refusal.delta","delta":"no"}`},
		{name: "responses tool", format: "openai-response", chunk: `{"type":"response.output_item.added","item":{"type":"function_call"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, req := performanceRequest(t, tc.format)
			chunk := func(s string, done bool) fakeStreamRead {
				return fakeStreamRead{response: pluginapi.HostModelStreamReadResponse{Payload: []byte(s), Done: done}}
			}
			for _, model := range performanceModels {
				fake.streamResponses[model] = pluginapi.HostModelStreamResponse{StreamID: model, StatusCode: 200}
			}
			fake.streamErrors[performanceModels[0]] = errors.New(unavailableCallback)
			fake.streamReads[performanceModels[1]] = []fakeStreamRead{chunk(tc.chunk, false), {err: errors.New(unavailableCallback)}}
			fake.streamReads[chainFirst] = []fakeStreamRead{chunk("", true)}
			answer := chainStreamText
			if tc.format == "openai-response" {
				answer = text
			}
			fake.streamReads[chainLast] = []fakeStreamRead{chunk(answer, true)}
			raw, err := executeStream(req)
			if err != nil {
				t.Fatal(err)
			}
			header := streamHeaderValue(t, raw, "X-Auto-Router")
			closed := waitPluginClose(t, fake)
			fake.mu.Lock()
			defer fake.mu.Unlock()
			want, emitted := performanceModels[:2], tc.chunk
			if tc.retry {
				want, emitted = performanceModels, answer
				if header != performanceHeader {
					t.Fatalf("header=%q", header)
				}
			}
			if !slices.Equal(fake.streamModels, want) || !slices.Equal(fake.emits, []string{emitted}) || (closed.Error == "") != tc.retry {
				t.Fatalf("models=%v chunks=%v close=%+v", fake.streamModels, fake.emits, closed)
			}
		})
	}
}
