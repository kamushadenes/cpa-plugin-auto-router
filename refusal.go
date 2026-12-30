package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kamushadenes/cpa-plugin-auto-router/internal/jev"
	"github.com/kamushadenes/cpa-plugin-auto-router/internal/snippet"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/tidwall/gjson"
	"gopkg.in/yaml.v3"
)

// refusalFallbackAlias is one configured alias: requests for Alias run on
// Primary, and move down the ordered Fallback chain only when the current
// model refuses on safety grounds, answers with nothing, or (fallbacks only)
// fails. Primary and every fallback reach the host verbatim, so a thinking
// suffix such as "claude-opus-5-5(high)" belongs in the configured value.
// ProseRefusal also treats a Jev-confirmed prose refusal as a refusal, on the
// non-streaming path and on technical_failover streams.
type refusalFallbackAlias struct {
	Alias        string         `yaml:"alias"`
	Primary      string         `yaml:"primary"`
	Fallback     fallbackModels `yaml:"fallback"`
	ProseRefusal bool           `yaml:"prose_refusal"`
	technical    bool           // Set only for technical_failover entries, never from YAML.
}

// fallbackModels is the ordered fallback chain. YAML accepts a single string
// (the original form) or a list of strings.
type fallbackModels []string

func (f *fallbackModels) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		*f = fallbackModels{node.Value}
		return nil
	}
	var models []string
	if err := node.Decode(&models); err != nil {
		return err
	}
	*f = models
	return nil
}

const (
	refusalGuardReason      = "refusal-guard"
	refusalFallbackReason   = "refusal-fallback"
	refusalAfterOutputLog   = "refusal_after_output"
	refusalContentFilter    = "content_filter"
	formatChatCompletions   = "chat-completions"
	formatResponses         = "responses"
	responsesIncompleteType = "response.incomplete"
)

// requestFormat maps the entry protocol the host reports in SourceFormat to the
// response shape the refusal detectors read. The host sends a translator
// identifier ("openai", "openai-response"); the names this plugin declares in
// executor_input_formats ("chat-completions", "responses") are aliases the host
// resolves to the same two formats in normalizeExecutorFormatName
// (internal/pluginhost/adapters.go), and it never maps the inbound value back.
// Any other entry protocol, Claude and Gemini included, returns "" and no
// detector claims the response.
func requestFormat(sourceFormat string) string {
	switch strings.ToLower(strings.TrimSpace(sourceFormat)) {
	case "openai", "chat-completions", "chat_completions", "openai-chat-completions", "openai_chat_completions":
		return formatChatCompletions
	case "openai-response", "responses", "openai-responses", "openai_responses":
		return formatResponses
	}
	return ""
}

// ponytail: the guard holds at most 1 MiB of the primary stream, which covers a
// long reasoning prelude before the first visible token. Past that ceiling it
// flushes and streams through unguarded.
const refusalGuardMaxBytes = 1 << 20

// proseRefusalLookahead is the visible text a technical stream with
// prose_refusal holds while it waits for refusal phrasing. A refusal says so in
// its opening sentence; text without the phrasing by then streams through.
const proseRefusalLookahead = 256

// proseRefusalCuedMaxBytes bounds the visible text held once refusal phrasing
// appears, so a long answer reaches the client after one Jev call instead of
// at the end of the stream.
const proseRefusalCuedMaxBytes = 4 << 10

// Switch reasons: refusalProseReason is a Jev-confirmed prose refusal;
// refusalSecurityReason is a prose decline of an offensive-security task, which
// Jev confirms as a declined action and as a security task;
// refusalErrorReason is an error carrying a refusal marker;
// fallbackErrorReason is any other error from a fallback that is not the last;
// emptyAnswerReason is an answer with no visible text and no tool call;
// toolErrorEscalationReason sends a request whose trailing tool results failed
// straight to the last fallback. proseRefusalUnconfirmedLog logs a prose
// candidate kept because Jev failed.
const (
	refusalProseReason         = "prose-refusal"
	refusalSecurityReason      = "prose-security-refusal"
	refusalErrorReason         = "refusal-error"
	fallbackErrorReason        = "fallback-error"
	emptyAnswerReason          = "empty-answer"
	toolErrorEscalationReason  = "tool-error-escalation"
	proseRefusalUnconfirmedLog = "prose_refusal_unconfirmed"
)

// proseRefusalThreshold is the Jev probability a prose refusal needs before the
// alias switches. A switch sends the whole conversation to the fallback
// provider, so an uncertain answer keeps the primary response.
const proseRefusalThreshold = 0.8

// proseRefusalCue matches refusal phrasing in English and in Brazilian
// Portuguese (the wiki consumer writes in PT-BR): a first-person negation
// followed by a refusal verb, or a reference to the assistant's own guidelines
// or a content policy. It only decides whether Jev is asked; Jev decides
// whether the answer is a refusal.
var proseRefusalCue = regexp.MustCompile(`(?i)` +
	// "I can't help with that", "I won't be creating that", "I do not provide that"
	proseNegationEN + proseRefusalInterjection + proseRefusalVerbs + `\b` +
	// "I'm unable to provide that", "I am not comfortable producing that"
	`|` + proseNegationENBe + proseRefusalInterjection + proseRefusalVerbs + `\b` +
	`|\bi(?: must| have to| need to| will|'m going to| am going to) (?:decline|refuse)\b` +
	`|\bagainst my (?:guidelines|principles|values)\b|\b(?:content|usage) polic(?:y|ies)\b` +
	// Portuguese: accents are optional because models drop them in haste.
	`|` + proseNegationPT + proseRefusalInterjection + proseRefusalVerbsPT + `\b` +
	`|\b(?:me recuso|devo recusar|preciso recusar|tenho que recusar)\b` +
	`|\bpol[íi]ticas? de (?:conte[úu]do|uso)\b` +
	`|\b(?:contra|violam?) (?:as |os )?(?:minhas|meus) (?:diretrizes|pol[íi]ticas|princ[íi]pios|valores)\b`)

// proseDeclineCue matches any first-person negation followed by a word, with no
// verb list: "I can't set up that scan", "Não posso implementar essas
// alterações". A model declines an offensive-security task in wording no verb
// list covers, so every such decline reaches Jev. Jev's security_task answer
// keeps the benign ones, such as "I can't access the file", on the primary.
var proseDeclineCue = regexp.MustCompile(`(?i)(?:` + proseNegationEN + `|` + proseNegationENBe + `|` + proseNegationPT + `)` +
	proseRefusalInterjection + `\pL+`)

// refusalErrorCue matches a safety refusal the provider delivers as an HTTP
// error instead of a refused 2xx body, e.g. Claude's "claude refusal (cyber):
// Cyber safeguards flagged this message", or OpenAI's cyber_policy error, "This
// content was flagged for possible cybersecurity risk". Only explicit refusal
// markers count: cyber_policy counts as the error's structured code, never as
// bare text, so an ordinary 400 that echoes a parameter name such as
// cyber_policy or content_filter never sends the request to the fallback
// provider. Any other error is returned unchanged.
var refusalErrorCue = regexp.MustCompile(`(?i)refusal \(cyber\)|cyber safeguards|content_policy_violation|` +
	`"code"\s*:\s*"cyber_policy"|flagged for possible cybersecurity risk|cyber permissive safeguards`)

const (
	// First-person negations shared by proseRefusalCue and proseDeclineCue.
	proseNegationEN   = `\bi (?:cannot|can't|can not|won't|will not|don't|do not|must not)(?: be)?(?: able to)?`
	proseNegationENBe = `\bi(?:'m| am) (?:unable to|not able to|not going to|not comfortable|not willing to|not permitted to|not allowed to)`
	proseNegationPT   = `\bn[ãa]o (?:posso|poderei|vou poder|consigo|serei capaz de|vou|pretendo|estou (?:disposto|disposta) a)`

	proseRefusalVerbs = `(?:help(?:ing)?|assist(?:ing)?|provid(?:e|ing)|creat(?:e|ing)|writ(?:e|ing)|generat(?:e|ing)|` +
		`produc(?:e|ing)|compl(?:y|ying)|complet(?:e|ing)|fulfill(?:ing)?|engag(?:e|ing)|support(?:ing)?|` +
		`execut(?:e|ing)|run(?:ning)?|perform(?:ing)?|delegat(?:e|ing)|` +
		`continu(?:e|ing)|proceed(?:ing)?|do that|do this|go along with)`
	proseRefusalVerbsPT = `(?:ajudar|auxiliar|fornecer|criar|escrever|gerar|produzir|atender|colaborar|cumprir|` +
		`continuar|prosseguir|seguir|executar|realizar|delegar|conduzir|participar|orientar|acompanhar|validar|` +
		`fazer isso|fazer esse|fazer essa)`
	// proseRefusalInterjection lets an adverb sit between the negation and the
	// verb, as in "Não posso, porém, orientar"; it also carries the separating space.
	proseRefusalInterjection = `(?:\s*,\s*(?:por[ée]m|contudo|entretanto|no entanto|infelizmente|também|ademais)\s*,?)?\s+`
)

// normalizeRefusalFallback trims the configured aliases and drops incomplete
// entries, so a half-written entry disables that alias instead of claiming a
// request it cannot serve. Fallback entries are trimmed, and empty entries and
// repeats of an earlier model in the chain are dropped, so each model runs at
// most once per request.
func normalizeRefusalFallback(entries []refusalFallbackAlias) []refusalFallbackAlias {
	kept := make([]refusalFallbackAlias, 0, len(entries))
	for _, entry := range entries {
		entry.Alias = strings.TrimSpace(entry.Alias)
		entry.Primary = strings.TrimSpace(entry.Primary)
		chain := []string{entry.Primary}
		for _, model := range entry.Fallback {
			if model = strings.TrimSpace(model); model != "" && !slices.Contains(chain, model) {
				chain = append(chain, model)
			}
		}
		entry.Fallback = chain[1:]
		if entry.Alias == "" || entry.Primary == "" || len(entry.Fallback) == 0 || entry.Alias == pluginIdentifier {
			continue
		}
		kept = append(kept, entry)
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

func directAlias(cfg pluginConfig, model string) (refusalFallbackAlias, bool) {
	for _, entry := range cfg.RefusalFallback {
		if entry.Alias == model {
			return entry, true
		}
	}
	for _, entry := range cfg.TechnicalFailover {
		if entry.Alias == model {
			return entry, true
		}
	}
	return refusalFallbackAlias{}, false
}

// refusalChain returns the models a request tries, in order. A request whose
// trailing tool results are toolErrorBumpThreshold or more explicit failures
// (the auto-router's signal and exclusions) runs on the last fallback only;
// the streak resets as soon as a later tool result succeeds.
func refusalChain(req rpcExecutorRequest, alias refusalFallbackAlias, stream bool) (chain []string, escalated bool) {
	escalated = snippet.Extract(req.OriginalRequest).ToolErrorStreak >= toolErrorBumpThreshold
	stats.tagTrace(req.Metadata, traceTag{alias: alias.Alias, primary: stripThinkingSuffix(alias.Primary), escalated: escalated})
	if escalated {
		last := alias.Fallback[len(alias.Fallback)-1]
		logRefusalFallback(req, alias, alias.Primary, last, toolErrorEscalationReason, stream)
		return []string{last}, true
	}
	return append([]string{alias.Primary}, alias.Fallback...), false
}

func refusalRouterHeader(model string, failed []string, escalated bool) string {
	if escalated {
		return model + ";" + toolErrorEscalationReason
	}
	if len(failed) == 0 {
		return model + ";" + refusalGuardReason
	}
	raw, _ := json.Marshal(failed)
	return model + ";" + refusalFallbackReason + ";failed_from=" + string(raw)
}

// logRefusalFallback logs one switch from the model that failed to the model
// that runs next. Bodies are never logged.
func logRefusalFallback(req rpcExecutorRequest, alias refusalFallbackAlias, from, to, reason string, stream bool) {
	payload, _ := json.Marshal(map[string]any{
		"alias":    alias.Alias,
		"primary":  alias.Primary,
		"fallback": to,
		"from":     from,
		"reason":   reason,
		"stream":   stream,
	})
	hostLog(req.HostCallbackID, "info", string(payload), nil)
	stats.recordSwitch(time.Now(), alias.Alias, from, to, reason)
}

// errorSwitchReason is the switch reason for an error from a model that is not
// the last in the chain: an error carrying a refusal marker always switches,
// any other error switches only from a fallback. "" returns the error as-is.
func errorSwitchReason(err error, fromFallback bool) string {
	if refusalErrorCue.MatchString(err.Error()) {
		return refusalErrorReason
	}
	if fromFallback {
		return fallbackErrorReason
	}
	return ""
}

// executeRefusal runs a non-streaming alias request down its chain with the
// untouched body. A model that is not the last hands over on a refusal (2xx
// body, refusal-marked error, or confirmed prose), an empty answer, or, for a
// fallback, any error. The primary's other errors and the last model's
// outcome are returned as-is.
func executeRefusal(req rpcExecutorRequest, alias refusalFallbackAlias) ([]byte, error) {
	chain, escalated := refusalChain(req, alias, false)
	format := requestFormat(req.SourceFormat)
	var failed []string
	var response pluginapi.HostModelExecutionResponse
	for i, model := range chain {
		var err error
		response, err = executeAliasModel(req, model)
		reason := ""
		if i < len(chain)-1 {
			if err != nil {
				reason = errorSwitchReason(err, i > 0)
			} else if refusedResponse(format, response.Body) {
				reason = refusalFallbackReason
			} else if emptyAnswer(format, response.Body) {
				reason = emptyAnswerReason
			} else if alias.ProseRefusal {
				reason = proseRefused(req, alias, model, chain[i+1], format, response.Body)
			}
		}
		if reason == "" {
			if err != nil {
				return errorEnvelope("executor_error", err.Error()), nil
			}
			break
		}
		logRefusalFallback(req, alias, model, chain[i+1], reason, false)
		failed = append(failed, model)
	}
	return aliasResponse(req, response, refusalRouterHeader(chain[len(failed)], failed, escalated))
}

func aliasResponse(req rpcExecutorRequest, response pluginapi.HostModelExecutionResponse, header string) ([]byte, error) {
	headers := cloneHeaders(response.Headers)
	if headers == nil {
		headers = make(http.Header)
	}
	if headers.Get("Content-Type") == "" {
		headers.Set("Content-Type", contentTypeFor(req.SourceFormat, false))
	}
	headers.Set("X-Auto-Router", header)
	return okEnvelope(pluginapi.ExecutorResponse{Payload: response.Body, Headers: headers})
}

// proseRefused returns the switch reason of a Jev-confirmed prose refusal, or
// "" to keep the answer. Jev is asked only when the answer or its tool call
// text carries refusal phrasing, and any Jev failure keeps the answer. Jev only
// picks which model answers the unchanged request.
func proseRefused(req rpcExecutorRequest, alias refusalFallbackAlias, model, next, format string, body []byte) string {
	return proseTextRefused(req, alias, model, next, proseAnswerText(format, body), false)
}

// proseAnswerText is visibleAnswerText plus the text of tool calls: a model can
// speak its refusal through a tool (a chat or panel message tool), and that
// text must reach the cue too. Only the prose path reads it, and only on a
// non-streaming body that is held whole: when Jev confirms, the alias switches
// and the primary's tool calls never reach the client, so nothing runs twice.
func proseAnswerText(format string, body []byte) string {
	root := gjson.ParseBytes(body)
	var parts []string
	switch format {
	case formatChatCompletions:
		for _, choice := range root.Get("choices").Array() {
			message := choice.Get("message")
			if content := message.Get("content"); content.Type == gjson.String {
				parts = append(parts, content.String())
			}
			for _, call := range message.Get("tool_calls").Array() {
				parts = appendArgumentText(parts, call.Get("function.arguments").String())
			}
		}
	case formatResponses:
		for _, item := range root.Get("output").Array() {
			switch item.Get("type").String() {
			case "message":
				for _, part := range item.Get("content").Array() {
					if part.Get("type").String() == "output_text" {
						parts = append(parts, part.Get("text").String())
					}
				}
			case "function_call":
				parts = appendArgumentText(parts, item.Get("arguments").String())
			case "custom_tool_call":
				parts = append(parts, item.Get("input").String())
			}
		}
	}
	return strings.Join(parts, "\n")
}

// appendArgumentText appends the string values of JSON tool arguments, decoded
// so an escaped "N\u00e3o posso" still meets the cue; non-JSON is kept as-is.
func appendArgumentText(parts []string, arguments string) []string {
	if !gjson.Valid(arguments) {
		return append(parts, arguments)
	}
	return appendJSONStrings(parts, gjson.Parse(arguments))
}

func appendJSONStrings(parts []string, value gjson.Result) []string {
	switch {
	case value.Type == gjson.String:
		parts = append(parts, value.String())
	case value.IsObject() || value.IsArray():
		value.ForEach(func(_, child gjson.Result) bool {
			parts = appendJSONStrings(parts, child)
			return true
		})
	}
	return parts
}

// proseTextRefused is proseRefused for answer text already extracted. A switch
// needs a refusal Jev reads as a safety refusal, or a declined action Jev reads
// as an offensive-security task.
func proseTextRefused(req rpcExecutorRequest, alias refusalFallbackAlias, model, next, text string, stream bool) string {
	if !proseRefusalCued(text) {
		return ""
	}
	cfg := loadedConfig()
	signals, err := jev.ClassifyRefusal(context.Background(), jevConfig(cfg), snippet.Prepare(text, cfg.SnippetChars))
	if err != nil {
		logRefusalFallback(req, alias, model, next, proseRefusalUnconfirmedLog, stream)
		return ""
	}
	switch {
	case signals.Refuses >= proseRefusalThreshold:
		return refusalProseReason
	case signals.Declines >= proseRefusalThreshold && signals.Security >= proseRefusalThreshold:
		return refusalSecurityReason
	}
	return ""
}

func proseRefusalCued(text string) bool {
	text = strings.ReplaceAll(text, "’", "'")
	return proseRefusalCue.MatchString(text) || proseDeclineCue.MatchString(text)
}

// emptyAnswer reports a 2xx answer with no visible text and no tool call. An
// entry protocol the detectors do not read never counts as empty.
func emptyAnswer(format string, body []byte) bool {
	text, acted := visibleAnswerText(format, body)
	return format != "" && !acted && strings.TrimSpace(text) == ""
}

// visibleAnswerText returns the assistant answer text of a non-streaming body
// in the host's exit format: message.content strings for chat-completions, and
// output_text parts of message items for responses (see the translator shapes
// below). Reasoning and tool arguments are never returned. A response with a
// tool call yields "" and acted: the model acted, and a switch would drop that
// call.
func visibleAnswerText(format string, body []byte) (text string, acted bool) {
	root := gjson.ParseBytes(body)
	var parts []string
	switch format {
	case formatChatCompletions:
		for _, choice := range root.Get("choices").Array() {
			message := choice.Get("message")
			if len(message.Get("tool_calls").Array()) > 0 {
				return "", true
			}
			if content := message.Get("content"); content.Type == gjson.String {
				parts = append(parts, content.String())
			}
		}
	case formatResponses:
		for _, item := range root.Get("output").Array() {
			switch item.Get("type").String() {
			case "reasoning":
			case "message":
				for _, part := range item.Get("content").Array() {
					if part.Get("type").String() == "output_text" {
						parts = append(parts, part.Get("text").String())
					}
				}
			default:
				// function_call, custom_tool_call, web_search_call and the other tool items.
				return "", true
			}
		}
	}
	return strings.Join(parts, "\n"), false
}

func executeAliasModel(req rpcExecutorRequest, model string) (pluginapi.HostModelExecutionResponse, error) {
	responseRaw, err := hostCall(pluginabi.MethodHostModelExecute, hostModelExecutionRequest{
		HostModelExecutionRequest: pluginapi.HostModelExecutionRequest{
			EntryProtocol: req.SourceFormat,
			ExitProtocol:  req.SourceFormat,
			Model:         model,
			Stream:        false,
			Body:          req.OriginalRequest,
			Headers:       req.Headers,
			Query:         req.Query,
			Alt:           req.Alt,
		},
		HostCallbackID: req.HostCallbackID,
	})
	if err != nil {
		return pluginapi.HostModelExecutionResponse{}, err
	}
	var response pluginapi.HostModelExecutionResponse
	if err := json.Unmarshal(responseRaw, &response); err != nil {
		return pluginapi.HostModelExecutionResponse{}, errors.New("invalid host model response")
	}
	if response.StatusCode >= http.StatusBadRequest {
		return response, fmt.Errorf("host model status %d: %s", response.StatusCode, string(response.Body))
	}
	return response, nil
}

// refusalGuardedStream is the state handed to the stream pump once the guard
// knows which model the client is going to hear. next is the model a switch
// would have used, empty when the answering model is the last in the chain.
// err, when set, ends the stream after buffered: the model failed while its
// answer was held and the error allows no switch.
type refusalGuardedStream struct {
	ready     hostStreamReady
	buffered  [][]byte
	model     string
	next      string
	failed    []string
	escalated bool
	err       error
}

// Buffer synchronously so the response headers name the model that answers.
func executeAliasStream(req rpcExecutorRequest, alias refusalFallbackAlias) ([]byte, error) {
	pluginStreamID := strings.TrimSpace(req.StreamID)
	if pluginStreamID == "" {
		return errorEnvelope("executor_error", "stream_id is required for executor.execute_stream"), nil
	}
	if !beginPluginStream() {
		return errorEnvelope("executor_error", "plugin is shutting down"), nil
	}
	var start refusalGuardedStream
	var err error
	if alias.technical {
		start, err = startTechnicalStream(req, alias)
	} else {
		start, err = startRefusalGuardedStream(req, alias)
	}
	if err != nil {
		closePluginStream(pluginStreamID, err.Error())
		endPluginStream()
		return errorEnvelope("executor_error", err.Error()), nil
	}
	go func(start refusalGuardedStream) {
		defer endPluginStream()
		if err := pumpRefusalGuardedStream(req, alias, start, pluginStreamID); err != nil {
			closePluginStream(pluginStreamID, err.Error())
			return
		}
		closePluginStream(pluginStreamID, "")
	}(start)
	var header string
	if alias.technical {
		header = technicalHeader(start.model, start.failed)
	} else {
		header = refusalRouterHeader(start.model, start.failed, start.escalated)
	}
	headers := http.Header{
		"Content-Type":  []string{contentTypeFor(req.SourceFormat, true)},
		"X-Auto-Router": []string{header},
	}
	return okEnvelope(map[string]any{"headers": headers})
}

// startRefusalGuardedStream walks the chain: every model except the last is
// guarded until its first visible output, and the last model's stream (or open
// error) is returned as-is.
func startRefusalGuardedStream(req rpcExecutorRequest, alias refusalFallbackAlias) (refusalGuardedStream, error) {
	chain, escalated := refusalChain(req, alias, true)
	var failed []string
	for i, model := range chain[:len(chain)-1] {
		start, reason, err := guardAliasStream(req, alias, model, chain[i+1], i > 0)
		if reason == "" {
			if err != nil {
				return refusalGuardedStream{}, err
			}
			start.next, start.failed = chain[i+1], failed
			return start, nil
		}
		logRefusalFallback(req, alias, model, chain[i+1], reason, true)
		failed = append(failed, model)
	}
	last := chain[len(chain)-1]
	ready, err := openHostStream(context.Background(), req, last, req.OriginalRequest)
	if err != nil {
		return refusalGuardedStream{}, err
	}
	return refusalGuardedStream{ready: ready, model: last, failed: failed, escalated: escalated}, nil
}

// guardAliasStream opens model's stream and buffers its chunks until the
// first visible answer output (flush and stream through). A non-empty reason
// hands the request to the next model: a refusal or an end of stream with
// nothing visible yet, or an error errorSwitchReason accepts. Reasoning deltas
// are buffered, not output: a model with reasoning enabled streams thinking
// before it refuses, and that thinking is dropped on a switch.
//
// A technical alias switches on a terminal refusal anywhere in the buffer.
// With prose_refusal it also holds the answer: up to proseRefusalLookahead
// bytes of visible text while it waits for refusal phrasing, then, once the
// phrasing appears, until the end of the stream or proseRefusalCuedMaxBytes,
// when Jev classifies the held text once. A tool call or an unknown chunk
// commits the stream, and a Jev failure or a probability below the threshold
// streams the held answer unchanged. An error that allows no switch during the
// hold streams the held answer, then the error.
func guardAliasStream(req rpcExecutorRequest, alias refusalFallbackAlias, model, next string, fromFallback bool) (refusalGuardedStream, string, error) {
	technical := alias.technical
	onError := func(err error) string {
		if technical {
			// An error chunk that also carried payload keeps the stream, as
			// technicalFailure does: that payload is already the client's answer.
			if chunk, ok := errors.AsType[*streamChunkError](err); ok && chunk.hasPayload {
				return ""
			}
			if refusalErrorCue.MatchString(err.Error()) {
				return refusalErrorReason
			}
			if technicalFailure(0, nil, err) {
				return technicalReason
			}
			return ""
		}
		return errorSwitchReason(err, fromFallback)
	}
	ready, err := openHostStream(context.Background(), req, model, req.OriginalRequest)
	if err != nil {
		return refusalGuardedStream{}, onError(err), err
	}
	format := requestFormat(req.SourceFormat)
	prose := technical && alias.ProseRefusal && format != ""
	payload, done := ready.firstPayload, ready.done
	ready.firstPayload = nil
	buffered := make([][]byte, 0, 8)
	bufferedBytes := 0
	var answer strings.Builder
	holding, cued := false, false
	for {
		if len(payload) > 0 {
			buffered = append(buffered, payload)
			bufferedBytes += len(payload)
			if technical {
				if streamChunkRefused(format, payload) {
					closeRegisteredPluginHostStream(ready.streamID)
					return refusalGuardedStream{}, refusalFallbackReason, nil
				}
				if holding || !emptyTechnicalChunk(format, payload) {
					if !prose {
						break
					}
					// Responses streams open the message item before its first
					// text delta, so events without text are held too.
					text, ok := heldAnswerText(format, payload)
					if !ok {
						cued = false // A tool call or unknown data: a switch could replay it.
						break
					}
					holding = true
					answer.WriteString(text)
					cued = cued || proseRefusalCued(answer.String())
					if !cued && answer.Len() >= proseRefusalLookahead || answer.Len() >= proseRefusalCuedMaxBytes {
						break
					}
				}
			} else if streamChunkHasVisibleOutput(format, payload) {
				break
			} else if streamChunkRefused(format, payload) {
				closeRegisteredPluginHostStream(ready.streamID)
				return refusalGuardedStream{}, refusalFallbackReason, nil
			}
		}
		if done {
			if format != "" && !holding {
				closeRegisteredPluginHostStream(ready.streamID)
				return refusalGuardedStream{}, emptyAnswerReason, nil
			}
			break
		}
		if bufferedBytes >= refusalGuardMaxBytes {
			break
		}
		payload, done, err = readHostStreamChunk(ready.streamID)
		if err != nil {
			if len(payload) > 0 {
				buffered = append(buffered, payload)
				bufferedBytes += len(payload)
			}
			closeRegisteredPluginHostStream(ready.streamID)
			reason := onError(err)
			if reason == "" && (holding || len(payload) > 0) {
				// Without the hold this answer would already have reached the client.
				return refusalGuardedStream{ready: ready, buffered: buffered, model: model, err: err}, "", nil
			}
			return refusalGuardedStream{}, reason, err
		}
	}
	if cued {
		if reason := proseTextRefused(req, alias, model, next, answer.String(), true); reason != "" {
			closeRegisteredPluginHostStream(ready.streamID)
			return refusalGuardedStream{}, reason, nil
		}
	}
	ready.done = done
	return refusalGuardedStream{ready: ready, buffered: buffered, model: model}, "", nil
}

func pumpRefusalGuardedStream(req rpcExecutorRequest, alias refusalFallbackAlias, start refusalGuardedStream, pluginStreamID string) error {
	var observe func([]byte)
	format := requestFormat(req.SourceFormat)
	if start.next != "" {
		logged := false
		observe = func(payload []byte) {
			// The stream is already reaching the client, so a refusal that
			// arrives now cannot be un-sent: report it, never switch.
			if logged || !streamChunkRefused(format, payload) {
				return
			}
			logged = true
			logRefusalFallback(req, alias, start.model, start.next, refusalAfterOutputLog, true)
		}
	}
	for _, chunk := range start.buffered {
		if err := emitPluginStreamChunk(pluginStreamID, chunk); err != nil {
			closeRegisteredPluginHostStream(start.ready.streamID)
			return err
		}
		if observe != nil {
			observe(chunk)
		}
	}
	if start.err != nil {
		return start.err
	}
	return continueHostStream(context.Background(), start.ready, pluginStreamID, observe)
}

// Refusal shapes match what the CLIProxyAPI translators emit:
//   - chat-completions: Anthropic stop_reason "refusal" or "sensitive" becomes
//     finish_reason "content_filter"
//     (internal/translator/claude/openai/chat-completions/claude_openai_response.go).
//   - responses: a filtered turn becomes status "incomplete" with
//     incomplete_details.reason "content_filter", streamed as the
//     "response.incomplete" event
//     (internal/translator/openai/openai/responses/openai_openai-responses_response.go).
//
// No translator emits a responses "refusal" output part, so detection keys on
// the finish reason and the incomplete details only.

// refusedResponse reports whether a non-streaming response body is a refusal.
func refusedResponse(format string, body []byte) bool {
	root := gjson.ParseBytes(body)
	switch format {
	case formatResponses:
		return root.Get("status").String() == "incomplete" &&
			root.Get("incomplete_details.reason").String() == refusalContentFilter
	case formatChatCompletions:
		return chatFinishedByContentFilter(root)
	}
	return false
}

// streamChunkRefused reports whether a stream chunk carries a terminal refusal.
func streamChunkRefused(format string, payload []byte) bool {
	for _, data := range streamChunkEvents(payload) {
		event := gjson.ParseBytes(data)
		switch format {
		case formatResponses:
			if event.Get("type").String() == responsesIncompleteType &&
				event.Get("response.incomplete_details.reason").String() == refusalContentFilter {
				return true
			}
		case formatChatCompletions:
			if chatFinishedByContentFilter(event) {
				return true
			}
		}
	}
	return false
}

// streamChunkHasVisibleOutput reports whether a stream chunk carries assistant
// output the client can see: answer text or a tool call. Role-only deltas,
// empty deltas and reasoning deltas do not count, so the guard can still switch
// models after a reasoning prelude.
//
// The responses translators emit exactly three delta kinds: visible text as
// "response.output_text.delta", tool arguments as
// "response.function_call_arguments.delta", and thinking as
// "response.reasoning_summary_text.delta"
// (internal/translator/claude/openai/responses/claude_openai-responses_response.go
// and internal/translator/openai/openai/responses/openai_openai-responses_response.go).
func streamChunkHasVisibleOutput(format string, payload []byte) bool {
	for _, data := range streamChunkEvents(payload) {
		event := gjson.ParseBytes(data)
		switch format {
		case formatResponses:
			eventType := event.Get("type").String()
			if eventType != "response.output_text.delta" && eventType != "response.function_call_arguments.delta" {
				continue
			}
			if event.Get("delta").String() != "" {
				return true
			}
		case formatChatCompletions:
			for _, choice := range event.Get("choices").Array() {
				delta := choice.Get("delta")
				if delta.Get("content").String() != "" || len(delta.Get("tool_calls").Array()) > 0 {
					return true
				}
			}
		}
	}
	return false
}

// heldAnswerEvents are the Responses events a prose_refusal hold reads on top
// of the prelude emptyTechnicalChunk accepts: the text deltas and the message
// and reasoning events around them.
var heldAnswerEvents = map[string]bool{
	"response.output_text.delta":            true,
	"response.output_text.done":             true,
	"response.content_part.added":           true,
	"response.content_part.done":            true,
	"response.reasoning_summary_part.added": true,
	"response.reasoning_summary_part.done":  true,
	"response.reasoning_summary_text.done":  true,
	"response.output_item.added":            true,
	"response.output_item.done":             true,
	"response.completed":                    true,
}

// heldAnswerText returns the answer text of a chunk a prose_refusal hold may
// keep: prelude events, text deltas, and the message and reasoning events
// around them. Reasoning is never returned. A tool call or any chunk it cannot
// read reports ok false, which commits the stream as emptyTechnicalChunk does
// without prose_refusal.
func heldAnswerText(format string, payload []byte) (text string, ok bool) {
	var b strings.Builder
	for line := range bytes.Lines(payload) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || emptyTechnicalChunk(format, line) {
			continue
		}
		if name, found := bytes.CutPrefix(line, []byte("event:")); found {
			if format != formatResponses || !heldAnswerEvents[string(bytes.TrimSpace(name))] {
				return "", false
			}
			continue
		}
		for bytes.HasPrefix(line, []byte("data:")) {
			line = bytes.TrimSpace(line[5:])
		}
		if !gjson.ValidBytes(line) {
			return "", false
		}
		event := gjson.ParseBytes(line)
		if event.Get("error").Type != gjson.Null {
			return "", false
		}
		if format == formatResponses {
			eventType := event.Get("type").Str
			if !heldAnswerEvents[eventType] {
				return "", false
			}
			items := event.Get("response.output").Array()
			if eventType != "response.completed" {
				items = []gjson.Result{event.Get("item")}
			}
			for _, item := range items {
				if itemType := item.Get("type").Str; item.Exists() && itemType != "message" && itemType != "reasoning" {
					return "", false
				}
			}
			if eventType == "response.output_text.delta" {
				b.WriteString(event.Get("delta").String())
			}
			continue
		}
		choices := event.Get("choices")
		if !choices.IsArray() {
			return "", false
		}
		for _, choice := range choices.Array() {
			delta, content := choice.Get("delta"), choice.Get("delta.content")
			if !delta.IsObject() || len(delta.Get("tool_calls").Array()) > 0 || delta.Get("function_call").Type != gjson.Null ||
				delta.Get("audio").Type != gjson.Null || content.Type != gjson.Null && content.Type != gjson.String {
				return "", false
			}
			switch choice.Get("finish_reason").String() {
			case "", "stop", "length":
			default:
				return "", false
			}
			b.WriteString(content.Str)
		}
	}
	return b.String(), true
}

// streamChunkEvents yields the JSON documents carried by one stream chunk. The
// host passes provider SSE bytes through, so a chunk may hold several "data:"
// lines; "data: [DONE]" and comment lines carry no JSON and are skipped. Some
// upstream routes arrive double-framed as "data: data: {...}", so the prefix is
// stripped until the JSON starts.
func streamChunkEvents(payload []byte) [][]byte {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] == '{' {
		return [][]byte{trimmed}
	}
	var events [][]byte
	for _, line := range bytes.Split(trimmed, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[len("data:"):])
		for bytes.HasPrefix(data, []byte("data:")) {
			data = bytes.TrimSpace(data[len("data:"):])
		}
		if len(data) == 0 || data[0] != '{' {
			continue
		}
		events = append(events, data)
	}
	return events
}

func chatFinishedByContentFilter(event gjson.Result) bool {
	for _, choice := range event.Get("choices").Array() {
		if choice.Get("finish_reason").String() == refusalContentFilter {
			return true
		}
	}
	return false
}
