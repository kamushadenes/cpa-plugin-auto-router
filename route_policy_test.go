package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kamushadenes/cpa-plugin-auto-router/internal/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const routePolicyYAML = "route_policy:\n  subscriptions: {OpenAI: codex, anthropic: claude}\n  open: {owner: OrcaRouter, provider: openai-compatible-orcarouter, min_gap: 15}\n"

const routePolicyTable = `benchmarks:
  arena-overall: {source: test, unit: elo}
models:
  sub-a:
    tier: mid
    vision: true
    owner: openai
    cost: {input: 1, output: 1}
    scores: {arena-overall: [{effort: "", value: 1500, margin: 1, date: "2026-12-01"}]}
  sub-b:
    tier: mid
    vision: true
    owner: anthropic
    cost: {input: 2, output: 2}
    scores: {arena-overall: [{effort: "", value: 1400, margin: 1, date: "2026-12-01"}]}
  open-x:
    tier: mid
    vision: true
    owner: orcarouter
    open: true
    cost: {input: 0.1, output: 0.1}
    scores: {arena-overall: [{effort: "", value: 1300, margin: 1, date: "2026-12-01"}]}
  paid-y:
    tier: mid
    vision: true
    owner: some-gateway
    cost: {input: 0.1, output: 0.1}
    scores: {arena-overall: [{effort: "", value: 1900, margin: 1, date: "2026-12-01"}]}
`

func configureRoutePolicyTest(t *testing.T, extraConfig, tableYAML string) {
	t.Helper()
	t.Setenv("TEST_JEV_KEY", "")
	path := t.TempDir() + "/models.yaml"
	if err := os.WriteFile(path, []byte(tableYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	config, err := json.Marshal(lifecycleRequest{ConfigYAML: []byte("enabled: true\njev_api_key_env: TEST_JEV_KEY\njev_base_url: http://127.0.0.1:1\njev_timeout_ms: 20\ntable_path: " + path + "\n" + extraConfig)})
	if err != nil {
		t.Fatal(err)
	}
	if err := configure(config); err != nil {
		t.Fatal(err)
	}
	store = session.New(time.Hour, 65536)
	pending = sync.Map{}
}

// routeAndExecute sends one auto-router request through routing and execution.
func routeAndExecute(t *testing.T, sessionID string) (envelope, pluginapi.ExecutorResponse) {
	t.Helper()
	request := pluginapi.ModelRouteRequest{
		RequestedModel: pluginIdentifier,
		SourceFormat:   "chat-completions",
		Headers:        http.Header{"X-Session-ID": []string{sessionID}},
		Body:           []byte(`{"messages":[{"role":"user","content":"do the work"}]}`),
	}
	if _, err := routeModel(marshalRoute(t, request)); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(rpcExecutorRequest{ExecutorRequest: pluginapi.ExecutorRequest{
		Model:           pluginIdentifier,
		SourceFormat:    request.SourceFormat,
		OriginalRequest: request.Body,
		Headers:         request.Headers,
	}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := execute(raw)
	if err != nil {
		t.Fatal(err)
	}
	return decodeHostEnvelope(t, result)
}

func ok200() pluginapi.HostModelExecutionResponse {
	return pluginapi.HostModelExecutionResponse{StatusCode: http.StatusOK, Body: []byte(`{"ok":true}`)}
}

func TestConfigureBuildsTheRoutePolicyFailClosed(t *testing.T) {
	configureRoutePolicyTest(t, routePolicyYAML, routePolicyTable)
	p := loadedConfig().policy
	if p == nil || p.Subscriptions["openai"] != "codex" || p.Subscriptions["anthropic"] != "claude" {
		t.Fatalf("subscriptions must be keyed by lower case owner: %+v", p)
	}
	if p.OpenOwner != "orcarouter" || p.OpenProvider != "openai-compatible-orcarouter" || p.OpenGap != 15 {
		t.Fatalf("%+v", p)
	}

	configureRoutePolicyTest(t, "route_policy:\n  subscriptions: {openai: codex}\n  open: {owner: orcarouter}\n", routePolicyTable)
	if p := loadedConfig().policy; p == nil || p.OpenOwner != "" || p.OpenProvider != "" {
		t.Fatalf("an open route needs both an owner and a provider: %+v", p)
	}

	configureRoutePolicyTest(t, "route_policy:\n  subscriptions: {openai: \"\", anthropic: \"  \"}\n", routePolicyTable)
	if loadedConfig().policy != nil {
		t.Fatal("a subscription without a provider key is not a route")
	}

	configureRoutePolicyTest(t, "", routePolicyTable)
	if loadedConfig().policy != nil {
		t.Fatal("no route_policy keeps the previous behaviour")
	}
}

func TestAutoRouteForcesTheProviderOfTheChosenSubscription(t *testing.T) {
	configureRoutePolicyTest(t, routePolicyYAML, routePolicyTable)
	fake := newFakeHostCalls()
	installFakeHost(t, fake)
	fake.executeResponses["sub-a"] = ok200()

	env, response := routeAndExecute(t, "policy-session")
	if !env.OK || string(response.Payload) != `{"ok":true}` {
		t.Fatalf("%+v %+v", env, response)
	}
	// paid-y scores far higher and costs less, but nothing proves it is a subscription
	if len(fake.executeModels) != 1 || fake.executeModels[0] != "sub-a(high)" || fake.executeProviders[0] != "codex" {
		t.Fatalf("models=%v providers=%v", fake.executeModels, fake.executeProviders)
	}
}

func TestAutoRouteWithoutPolicyOrWithAnOldTableSendsNoForcedProvider(t *testing.T) {
	configureRoutePolicyTest(t, "", routePolicyTable)
	fake := newFakeHostCalls()
	installFakeHost(t, fake)
	fake.executeResponses["paid-y"] = ok200()
	if env, _ := routeAndExecute(t, "legacy-session"); !env.OK {
		t.Fatalf("%+v", env)
	}
	if fake.executeModels[0] != "paid-y(high)" || fake.executeProviders[0] != "" {
		t.Fatalf("models=%v providers=%v", fake.executeModels, fake.executeProviders)
	}

	oldTable := strings.NewReplacer("    owner: openai\n", "", "    owner: anthropic\n", "", "    owner: orcarouter\n", "", "    owner: some-gateway\n", "", "    open: true\n", "").Replace(routePolicyTable)
	configureRoutePolicyTest(t, routePolicyYAML, oldTable)
	fake = newFakeHostCalls()
	installFakeHost(t, fake)
	fake.executeResponses["paid-y"] = ok200()
	if env, _ := routeAndExecute(t, "old-table-session"); !env.OK {
		t.Fatalf("%+v", env)
	}
	if fake.executeProviders[0] != "" {
		t.Fatalf("a table without owners cannot tell routes apart, so the policy stays off: %v", fake.executeProviders)
	}
}

func TestFailoverStaysOnSubscriptionsThenUsesTheDedicatedOpenRoute(t *testing.T) {
	configureRoutePolicyTest(t, routePolicyYAML, routePolicyTable)
	fake := newFakeHostCalls()
	installFakeHost(t, fake)
	limited := pluginapi.HostModelExecutionResponse{StatusCode: http.StatusTooManyRequests, Body: []byte(`{"error":"rate limit"}`)}
	fake.executeResponses["sub-a"] = limited
	fake.executeResponses["sub-b"] = limited
	fake.executeResponses["open-x"] = ok200()

	env, response := routeAndExecute(t, "failover-policy-session")
	if !env.OK {
		t.Fatalf("%+v", env)
	}
	want := []string{"codex", "claude", "openai-compatible-orcarouter"}
	if strings.Join(fake.executeProviders, ",") != strings.Join(want, ",") {
		t.Fatalf("providers=%v models=%v", fake.executeProviders, fake.executeModels)
	}
	if got := response.Headers.Get("X-Auto-Router"); !strings.HasPrefix(got, "open-x(high);failover;") {
		t.Fatalf("X-Auto-Router = %q", got)
	}
	for _, entry := range fake.logs {
		if fields := decisionLogFields(t, entry); fields["reason"] == "failover" && (fields["route"] != "open" || fields["provider"] != "openai-compatible-orcarouter") {
			t.Fatalf("the failover log must name the route: %#v", fields)
		}
	}
}

func TestMissingForcedRouteMovesOnButRefusalsAndPolicyErrorsDoNot(t *testing.T) {
	configureRoutePolicyTest(t, routePolicyYAML, routePolicyTable)
	fake := newFakeHostCalls()
	installFakeHost(t, fake)
	fake.executeErrors["sub-a"] = errors.New("auth_not_found: no auth available (providers=codex, model=sub-a)")
	fake.executeResponses["sub-b"] = ok200()
	if env, _ := routeAndExecute(t, "missing-route-session"); !env.OK || fake.executeProviders[len(fake.executeProviders)-1] != "claude" {
		t.Fatalf("%+v providers=%v", env, fake.executeProviders)
	}

	// a refusal or a content policy error is not a reason to look for another model
	configureRoutePolicyTest(t, routePolicyYAML, routePolicyTable)
	fake = newFakeHostCalls()
	installFakeHost(t, fake)
	fake.executeResponses["sub-a"] = pluginapi.HostModelExecutionResponse{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"type":"invalid_request_error","code":"content_policy_violation"}}`)}
	fake.executeResponses["sub-b"] = ok200()
	fake.executeResponses["open-x"] = ok200()
	if env, _ := routeAndExecute(t, "refusal-session"); env.OK || len(fake.executeModels) != 1 {
		t.Fatalf("%+v models=%v", env, fake.executeModels)
	}

	// without a forced provider a missing route is still returned as it arrives
	configureRoutePolicyTest(t, "", routePolicyTable)
	fake = newFakeHostCalls()
	installFakeHost(t, fake)
	fake.executeErrors["paid-y"] = errors.New("auth_not_found: no auth available")
	if env, _ := routeAndExecute(t, "plain-session"); env.OK || len(fake.executeModels) != 1 {
		t.Fatalf("%+v models=%v", env, fake.executeModels)
	}
}

func TestStreamingRouteForcesTheProvider(t *testing.T) {
	configureRoutePolicyTest(t, routePolicyYAML, routePolicyTable)
	fake := newFakeHostCalls()
	installFakeHost(t, fake)
	fake.streamResponses["sub-a"] = pluginapi.HostModelStreamResponse{StatusCode: http.StatusOK, StreamID: "s1"}
	fake.streamReads["s1"] = []fakeStreamRead{{response: pluginapi.HostModelStreamReadResponse{Payload: []byte("data: {}\n\n"), Done: true}}}

	request := pluginapi.ModelRouteRequest{
		RequestedModel: pluginIdentifier,
		SourceFormat:   "chat-completions",
		Headers:        http.Header{"X-Session-ID": []string{"stream-policy-session"}},
		Body:           []byte(`{"messages":[{"role":"user","content":"stream it"}],"stream":true}`),
	}
	if _, err := routeModel(marshalRoute(t, request)); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(rpcExecutorRequest{StreamID: "plugin-stream", ExecutorRequest: pluginapi.ExecutorRequest{
		Model: pluginIdentifier, SourceFormat: request.SourceFormat, OriginalRequest: request.Body, Headers: request.Headers,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := executeStream(raw); err != nil {
		t.Fatal(err)
	}
	waitPluginClose(t, fake)
	if len(fake.streamProviders) != 1 || fake.streamProviders[0] != "codex" || fake.streamModels[0] != "sub-a(high)" {
		t.Fatalf("models=%v providers=%v", fake.streamModels, fake.streamProviders)
	}
}
