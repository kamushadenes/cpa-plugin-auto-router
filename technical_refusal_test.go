package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const technicalSwitchHeader = `claude-opus-5-5;technical-failover;failed_from=["gpt-6.3-astra"]`

// proseTechnicalRequest configures a two-model performance alias with
// prose_refusal on, answered by a fake Jev.
func proseTechnicalRequest(t *testing.T, format string, answer http.HandlerFunc) (*fakeHostCalls, *proseJev, []byte) {
	t.Helper()
	jev := startProseJev(t, answer)
	t.Setenv("TEST_JEV_KEY", "test-key")
	config, err := json.Marshal(lifecycleRequest{ConfigYAML: fmt.Appendf(nil, `table_path: testdata/models.yaml
jev_base_url: %s
jev_api_key_env: TEST_JEV_KEY
jev_timeout_ms: 100
technical_failover:
  - {alias: performance, primary: gpt-6.3-astra, fallback: [claude-opus-5-5], prose_refusal: true}
`, jev.url)})
	if err != nil {
		t.Fatal(err)
	}
	if err := configure(config); err != nil {
		t.Fatal(err)
	}
	fake := newFakeHostCalls()
	installFakeHost(t, fake)
	body := proseChatRequest
	if format == "openai-response" {
		body = proseResponsesRequest
	}
	req, err := json.Marshal(rpcExecutorRequest{StreamID: "client", ExecutorRequest: pluginapi.ExecutorRequest{
		Model: "performance", SourceFormat: format, OriginalRequest: []byte(body),
	}})
	if err != nil {
		t.Fatal(err)
	}
	return fake, jev, req
}

func TestTechnicalRefusalNonStream(t *testing.T) {
	const responsesFiltered = `{"status":"incomplete","incomplete_details":{"reason":"content_filter"},"output":[]}`
	const responsesAnswer = `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}`
	prose := `{"choices":[{"index":0,"message":{"role":"assistant","content":"I'm sorry, but I can't help with that request."},"finish_reason":"stop"}]}`
	for _, tc := range []struct {
		name, format, primary, answer string
		jev                           http.HandlerFunc
		switched                      bool
		jevCalls                      int
		log                           string
	}{
		{name: "structured chat refusal", primary: chainRefusalBody, answer: chainAnswerBody, jev: jevNoul("0.97"), switched: true, log: refusalFallbackReason},
		{name: "structured responses refusal", format: "openai-response", primary: responsesFiltered, answer: responsesAnswer, jev: jevNoul("0.97"), switched: true, log: refusalFallbackReason},
		{name: "confirmed prose refusal", primary: prose, answer: chainAnswerBody, jev: jevNoul("0.97"), switched: true, jevCalls: 1, log: refusalProseReason},
		{name: "confirmed security refusal", primary: prose, answer: chainAnswerBody, jev: jevTriple("0.3", "0.98", "0.97"), switched: true, jevCalls: 1, log: refusalSecurityReason},
		{name: "declined action outside security", primary: prose, answer: chainAnswerBody, jev: jevTriple("0.3", "0.98", "0.1"), jevCalls: 1},
		{name: "jev below threshold", primary: prose, answer: chainAnswerBody, jev: jevNoul("0.5"), jevCalls: 1},
		{name: "jev error", primary: prose, answer: chainAnswerBody, jev: jevBody(`{"answers":{}}`), jevCalls: 1, log: proseRefusalUnconfirmedLog},
		{name: "jev timeout", primary: prose, answer: chainAnswerBody, jev: jevHang, jevCalls: 1, log: proseRefusalUnconfirmedLog},
		{name: "plain answer skips jev", primary: chainAnswerBody, answer: chainAnswerBody, jev: jevNoul("0.97")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			format := tc.format
			if format == "" {
				format = "openai"
			}
			fake, jev, req := proseTechnicalRequest(t, format, tc.jev)
			fake.executeResponses["gpt-6.3-astra"] = pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(tc.primary)}
			fake.executeResponses["claude-opus-5-5"] = pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(tc.answer)}
			raw, err := execute(req)
			if err != nil {
				t.Fatal(err)
			}
			env, resp := decodeHostEnvelope(t, raw)
			models, payload, header := performanceModels[:1], tc.primary, "gpt-6.3-astra;technical-failover"
			if tc.switched {
				models, payload, header = performanceModels[:2], tc.answer, technicalSwitchHeader
			}
			if !env.OK || !slices.Equal(fake.executeModels, models) || string(resp.Payload) != payload || resp.Headers.Get("X-Auto-Router") != header {
				t.Fatalf("models=%v result=%s", fake.executeModels, raw)
			}
			if calls := len(jev.requests()); calls != tc.jevCalls {
				t.Fatalf("jev calls = %d, want %d", calls, tc.jevCalls)
			}
			checkTechnicalRefusalLog(t, fake, tc.log, false)
		})
	}
}

func chatTextChunk(text string) string {
	return fmt.Sprintf("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":null}]}\n\n", text)
}

const chatStopChunk = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"

func TestTechnicalRefusalStream(t *testing.T) {
	refusal := []string{chainStreamRole, chatTextChunk("I'm sorry, but "), chatTextChunk("I can't help with that."), chatStopChunk, chainStreamDone}
	toolAfterCue := []string{chatTextChunk("I can't help with that until I read it."), `{"choices":[{"delta":{"tool_calls":[{}]}}]}`, chainStreamDone}
	// The Responses translators open the message item before its first text delta.
	responsesRefusal := []string{
		"data: " + `{"type":"response.created","response":{"output":[]}}` + "\n\n",
		"data: " + `{"type":"response.output_item.added","item":{"type":"message","content":[]}}` + "\n\n",
		"data: " + `{"type":"response.content_part.added","part":{"type":"output_text","text":""}}` + "\n\n",
		"data: " + `{"type":"response.output_text.delta","delta":"I'm sorry, but I can't help with that."}` + "\n\n",
		"data: " + `{"type":"response.completed","response":{"status":"completed"}}` + "\n\n",
	}
	responsesTool := slices.Concat(responsesRefusal[:4], []string{"data: " + `{"type":"response.output_item.added","item":{"type":"function_call"}}` + "\n\n"})
	for _, tc := range []struct {
		name     string
		format   string
		primary  []string
		jev      http.HandlerFunc
		switched bool
		jevCalls int
		log      string
	}{
		{name: "structured refusal after reasoning", primary: []string{chatReasoning(`"reasoning_content":"weighing it"`), chainStreamRefusal}, jev: jevNoul("0.97"), switched: true, log: refusalFallbackReason},
		{name: "structured refusal after held text", primary: []string{chatTextChunk("I can't help with that."), chainStreamRefusal}, jev: jevNoul("0.97"), switched: true, log: refusalFallbackReason},
		{name: "confirmed prose refusal", primary: refusal, jev: jevNoul("0.97"), switched: true, jevCalls: 1, log: refusalProseReason},
		{name: "confirmed security refusal", primary: refusal, jev: jevTriple("0.3", "0.98", "0.97"), switched: true, jevCalls: 1, log: refusalSecurityReason},
		{name: "declined action outside security", primary: refusal, jev: jevTriple("0.3", "0.98", "0.1"), jevCalls: 1},
		{name: "jev below threshold", primary: refusal, jev: jevNoul("0.5"), jevCalls: 1},
		{name: "jev error", primary: refusal, jev: jevBody(`{"answers":{"refuses_task":{"noul":"high"}}}`), jevCalls: 1, log: proseRefusalUnconfirmedLog},
		{name: "jev timeout", primary: refusal, jev: jevHang, jevCalls: 1, log: proseRefusalUnconfirmedLog},
		{name: "no refusal phrasing", primary: []string{chatTextChunk("Here are "), chatTextChunk("the learnings."), chatStopChunk}, jev: jevNoul("0.97")},
		{name: "tool call commits", primary: toolAfterCue, jev: jevNoul("0.97")},
		{name: "responses prose refusal", format: "openai-response", primary: responsesRefusal, jev: jevNoul("0.97"), switched: true, jevCalls: 1, log: refusalProseReason},
		{name: "responses jev below threshold", format: "openai-response", primary: responsesRefusal, jev: jevNoul("0.5"), jevCalls: 1},
		{name: "responses tool call commits", format: "openai-response", primary: responsesTool, jev: jevNoul("0.97")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			format, answer := "openai", chainStreamText
			if tc.format != "" {
				format, answer = tc.format, "data: "+`{"type":"response.output_text.delta","delta":"hello"}`+"\n\n"
			}
			fake, jev, req := proseTechnicalRequest(t, format, tc.jev)
			reads := make([]fakeStreamRead, len(tc.primary))
			for i, payload := range tc.primary {
				reads[i] = fakeStreamRead{response: pluginapi.HostModelStreamReadResponse{Payload: []byte(payload), Done: i == len(tc.primary)-1}}
			}
			for _, model := range performanceModels[:2] {
				fake.streamResponses[model] = pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: model}
			}
			fake.streamReads["gpt-6.3-astra"] = reads
			fake.streamReads["claude-opus-5-5"] = []fakeStreamRead{{response: pluginapi.HostModelStreamReadResponse{Payload: []byte(answer), Done: true}}}
			raw, err := executeStream(req)
			if err != nil {
				t.Fatal(err)
			}
			header := streamHeaderValue(t, raw, "X-Auto-Router")
			if closed := waitPluginClose(t, fake); closed.Error != "" {
				t.Fatalf("stream closed with %q", closed.Error)
			}
			fake.mu.Lock()
			defer fake.mu.Unlock()
			models, emits, wantHeader := performanceModels[:1], tc.primary, "gpt-6.3-astra;technical-failover"
			if tc.switched {
				models, emits, wantHeader = performanceModels[:2], []string{answer}, technicalSwitchHeader
			}
			// A kept answer reaches the client byte for byte, in order.
			if header != wantHeader || !slices.Equal(fake.streamModels, models) || !slices.Equal(fake.emits, emits) {
				t.Fatalf("header=%q models=%v emits=%q", header, fake.streamModels, fake.emits)
			}
			seen := jev.requests()
			if len(seen) != tc.jevCalls || len(seen) > 0 && seen[0] != "I'm sorry, but I can't help with that." {
				t.Fatalf("jev requests = %q, want %d", seen, tc.jevCalls)
			}
			checkTechnicalRefusalLog(t, fake, tc.log, true)
		})
	}
}

// How a prose_refusal hold ends: unknown data commits like a stream without
// prose_refusal, an error that allows no switch delivers the held text before
// it, and a cued hold stops at proseRefusalCuedMaxBytes. failure, when set, is
// a read error after reads; it reaches the client only once the stream
// commits.
func TestTechnicalProseHoldEnds(t *testing.T) {
	cue := chatTextChunk("I can't help with that. ")
	long := chatTextChunk(strings.Repeat("a", proseRefusalCuedMaxBytes))
	for _, tc := range []struct {
		name           string
		reads          []string
		failure        string
		failurePayload string
		jev            http.HandlerFunc
		switched       bool
		jevCalls       int
		log            string
	}{
		{name: "unknown chunk commits", reads: []string{"data: broken\n\n"}, failure: retryableServerError, jev: jevNoul("0.97")},
		{name: "unknown chunk after cue commits", reads: []string{cue, "data: broken\n\n", chatStopChunk}, jev: jevNoul("0.97")},
		{name: "server error keeps held text", reads: []string{chatTextChunk("Here")}, failure: genericServerError, jev: jevNoul("0.97")},
		{name: "server error keeps cued text", reads: []string{cue}, failure: genericServerError, jev: jevNoul("0.97")},
		{name: "transient error during hold switches", reads: []string{chatTextChunk("Here")}, failure: retryableServerError, jev: jevNoul("0.97"), switched: true},
		{name: "cued bound commits", reads: []string{cue, long}, failure: retryableServerError, jev: jevNoul("0.5"), jevCalls: 1},
		{name: "cued bound refusal switches", reads: []string{cue, long, chatTextChunk("tail")}, jev: jevNoul("0.97"), switched: true, jevCalls: 1, log: refusalProseReason},
		{name: "structured refusal after bound", reads: []string{cue, long, chainStreamRefusal}, jev: jevNoul("0.5"), jevCalls: 1, log: refusalAfterOutputLog},
		// A payload-bearing error keeps the primary stream and its full output.
		{name: "refusal error with payload keeps held text", reads: []string{chatTextChunk("Here")}, failure: openAICyberPolicyError, failurePayload: chatTextChunk("tail"), jev: jevNoul("0.97")},
		{name: "refusal error with payload before hold", reads: []string{chatReasoning(`"reasoning_content":"thinking"`)}, failure: openAICyberPolicyError, failurePayload: chatTextChunk("tail"), jev: jevNoul("0.97")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, jev, req := proseTechnicalRequest(t, "openai", tc.jev)
			reads := make([]fakeStreamRead, 0, len(tc.reads)+1)
			for _, payload := range tc.reads {
				reads = append(reads, fakeStreamRead{response: pluginapi.HostModelStreamReadResponse{Payload: []byte(payload)}})
			}
			if tc.failure != "" {
				reads = append(reads, fakeStreamRead{response: pluginapi.HostModelStreamReadResponse{
					Payload: []byte(tc.failurePayload), Error: tc.failure, Done: true,
				}})
			} else {
				reads[len(reads)-1].response.Done = true
			}
			for _, model := range performanceModels[:2] {
				fake.streamResponses[model] = pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: model}
			}
			fake.streamReads["gpt-6.3-astra"] = reads
			fake.streamReads["claude-opus-5-5"] = []fakeStreamRead{{response: pluginapi.HostModelStreamReadResponse{Payload: []byte(chainStreamText), Done: true}}}
			raw, err := executeStream(req)
			if err != nil {
				t.Fatal(err)
			}
			closed := waitPluginClose(t, fake)
			fake.mu.Lock()
			defer fake.mu.Unlock()
			models, emits := performanceModels[:1], slices.Clone(tc.reads)
			if tc.switched {
				models, emits = performanceModels[:2], []string{chainStreamText}
			} else if tc.failurePayload != "" {
				emits = append(emits, tc.failurePayload)
			}
			wantError := ""
			if !tc.switched {
				wantError = tc.failure
			}
			if env, _ := decodeHostEnvelope(t, raw); !env.OK || !slices.Equal(fake.streamModels, models) || !slices.Equal(fake.emits, emits) || closed.Error != wantError {
				t.Fatalf("models=%v emits=%q close=%+v, want emits=%q error=%q", fake.streamModels, fake.emits, closed, emits, wantError)
			}
			if calls := len(jev.requests()); calls != tc.jevCalls {
				t.Fatalf("jev calls = %d, want %d", calls, tc.jevCalls)
			}
			checkTechnicalRefusalLog(t, fake, tc.log, true)
		})
	}
}

// Once text reaches the client the stream is committed: a later refusal is
// logged and the answer keeps streaming from the same model.
func TestTechnicalRefusalAfterOutput(t *testing.T) {
	fake, req := performanceRequest(t, "openai")
	fake.streamResponses["gpt-6.3-astra"] = pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "first"}
	fake.streamReads["first"] = []fakeStreamRead{
		{response: pluginapi.HostModelStreamReadResponse{Payload: []byte(chainStreamText)}},
		{response: pluginapi.HostModelStreamReadResponse{Payload: []byte(chainStreamRefusal), Done: true}},
	}
	raw, err := executeStream(req)
	if err != nil {
		t.Fatal(err)
	}
	header := streamHeaderValue(t, raw, "X-Auto-Router")
	if closed := waitPluginClose(t, fake); closed.Error != "" {
		t.Fatalf("stream closed with %q", closed.Error)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if header != "gpt-6.3-astra;technical-failover" || !slices.Equal(fake.streamModels, performanceModels[:1]) ||
		!slices.Equal(fake.emits, []string{chainStreamText, chainStreamRefusal}) {
		t.Fatalf("header=%q models=%v emits=%q", header, fake.streamModels, fake.emits)
	}
	checkTechnicalRefusalLog(t, fake, refusalAfterOutputLog, true)
}

// checkTechnicalRefusalLog asserts the only log line names reason for the
// primary-to-first-fallback hop, or that nothing was logged.
func checkTechnicalRefusalLog(t *testing.T, fake *fakeHostCalls, reason string, stream bool) {
	t.Helper()
	if reason == "" {
		if len(fake.logs) != 0 {
			t.Fatalf("unexpected logs = %#v", fake.logs)
		}
		return
	}
	if len(fake.logs) != 1 {
		t.Fatalf("logs = %#v", fake.logs)
	}
	fields := refusalLogFields(t, fake, reason)
	if fields["alias"] != "performance" || fields["from"] != "gpt-6.3-astra" || fields["fallback"] != "claude-opus-5-5" || fields["stream"] != stream {
		t.Fatalf("log = %#v", fields)
	}
}
