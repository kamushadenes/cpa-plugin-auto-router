package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

const technicalReason = "technical-failover"

// A nested alias could invoke the classifier or a different retry policy.
func normalizeTechnical(cfg pluginConfig) []refusalFallbackAlias {
	entries := normalizeRefusalFallback(cfg.TechnicalFailover)
	reserved := map[string]bool{pluginIdentifier: true}
	for _, alias := range cfg.RefusalFallback {
		reserved[alias.Alias] = true
	}
	nested := func(model string) bool {
		name := stripThinkingSuffix(model)
		return reserved[name] || slices.ContainsFunc(entries, func(a refusalFallbackAlias) bool { return a.Alias == name })
	}
	kept := make([]refusalFallbackAlias, 0, len(entries))
	for _, entry := range entries {
		if reserved[entry.Alias] || stripThinkingSuffix(entry.Alias) != entry.Alias || nested(entry.Primary) || slices.ContainsFunc(entry.Fallback, nested) {
			continue
		}
		reserved[entry.Alias] = true
		entry.technical = true
		kept = append(kept, entry)
	}
	return kept
}

func technicalHeader(model string, failed []string) string {
	header := model + ";" + technicalReason
	if len(failed) == 0 {
		return header
	}
	raw, _ := json.Marshal(failed)
	return header + ";failed_from=" + string(raw)
}

func executeTechnical(req rpcExecutorRequest, alias refusalFallbackAlias) ([]byte, error) {
	chain := append([]string{alias.Primary}, alias.Fallback...)
	format := requestFormat(req.SourceFormat)
	for i := 0; ; i++ {
		model := chain[i]
		resp, err := executeAliasModel(req, model)
		if err != nil {
			if i < len(chain)-1 && refusalErrorCue.MatchString(err.Error()) {
				logRefusalFallback(req, alias, model, chain[i+1], refusalErrorReason, false)
				continue
			}
			if i < len(chain)-1 && technicalFailure(resp.StatusCode, resp.Body, err) {
				continue
			}
			return errorEnvelope("executor_error", err.Error()), nil
		}
		if i < len(chain)-1 && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if refusedResponse(format, resp.Body) {
				logRefusalFallback(req, alias, model, chain[i+1], refusalFallbackReason, false)
				continue
			}
			if emptyTechnicalAnswer(format, resp.Body) {
				continue
			}
			if alias.ProseRefusal {
				if reason := proseRefused(req, alias, model, chain[i+1], format, resp.Body); reason != "" {
					logRefusalFallback(req, alias, model, chain[i+1], reason, false)
					continue
				}
			}
		}
		return aliasResponse(req, resp, technicalHeader(model, chain[:i]))
	}
}

func startTechnicalStream(req rpcExecutorRequest, alias refusalFallbackAlias) (refusalGuardedStream, error) {
	chain := append([]string{alias.Primary}, alias.Fallback...)
	for i, model := range chain[:len(chain)-1] {
		start, reason, err := guardAliasStream(req, alias, model, chain[i+1], false)
		if reason == "" {
			start.next, start.failed = chain[i+1], chain[:i]
			return start, err
		}
		if reason == refusalFallbackReason || reason == refusalProseReason || reason == refusalSecurityReason || reason == refusalErrorReason {
			logRefusalFallback(req, alias, model, chain[i+1], reason, true)
		}
	}
	last := chain[len(chain)-1]
	ready, err := openHostStream(context.Background(), req, last, req.OriginalRequest)
	return refusalGuardedStream{ready: ready, model: last, failed: chain[:len(chain)-1]}, err
}

// Host callbacks can lose the status. Accept only explicit transient errors;
// a bare 500 or a client deadline does not establish an upstream outage.
var transientMessage = regexp.MustCompile(`(?i)^(?:host model )?(?:(?:http|status|http status)\s+)?` +
	`(?:429|502|503|504|529|(?:5\d\d[: ]+|429[: ]+)?(?:too many requests|rate[ _-]?limit(?:ed|[ _-]exceeded|_error)?|` +
	`(?:server |model )?overload(?:ed)?(?:_error)?|bad gateway|(?:service|upstream|temporarily)[ _-]unavailable|` +
	`(?:gateway|upstream)[ _-]time(?:d )?out|stream stalled|connection reset by peer|connection refused))\.?$`)

var modelUnavailableMessage = regexp.MustCompile(`(?i)\b(?:model[_ -]?not[_ -]?found|unknown provider for model|(?:requested )?model (?:is )?(?:not found|unavailable|not available))\b`)

// The whole code or type, not a substring of it: a missing model is reported
// with a catalog code or the invalid request type and nothing else. Any other
// value, conflicting or merely ambiguous, is a different failure.
var modelUnavailableCode = regexp.MustCompile(`(?i)^(?:(?:requested[_ -]?)?model[_ -]?(?:not[_ -]?found|unavailable|not[_ -]?available)|` +
	`not[_ -]?found(?:[_ -]?error)?|invalid[_ -]?request(?:[_ -]?error)?)$`)

// Free text and other values still stop a retry when they read as policy,
// refusal, authentication, or cancellation.
var modelUnavailableConflict = regexp.MustCompile(`(?i)refus|policy|filter|safety|safeguard|blocked|moderation|sensitive|auth|forbidden|permission|cancel|deadline|quota|billing|\btool_call|function_call`)

// 400 and 404 are how a provider reports a model its catalog does not have;
// 429 is a rate limit the next model can still answer. Every other 4xx is a
// permanent client failure that another model does not resolve.
func permanentClientStatus(status int) bool {
	return status >= 400 && status < 500 && status != 400 && status != 404 && status != 429
}

// Providers carry the HTTP status in a field as well, under any of these names.
func statusField(key string) bool {
	switch normalizeKey(key) {
	case "status", "statuscode", "httpstatus", "httpstatuscode":
		return true
	}
	return false
}

// The provider's own classification of the failure.
func codeField(key string) bool {
	switch normalizeKey(key) {
	case "code", "type", "errorcode", "errortype":
		return true
	}
	return false
}

func normalizeKey(key string) string {
	return strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(key))
}

// Conflict keys are exact after removing separators, so author is not auth.
func modelUnavailableConflictKey(key string) bool {
	switch normalizeKey(key) {
	case "refusal", "refused", "policy", "policydecision", "contentpolicy", "filter", "filtered", "contentfilter",
		"safety", "safeguard", "blocked", "moderation", "sensitive", "auth", "authentication", "authorization",
		"forbidden", "permission", "cancel", "canceled", "cancelled", "deadline", "quota", "billing",
		"toolcall", "toolcalls", "functioncall", "functioncalls":
		return true
	}
	return false
}

// A code or type is positive proof of a missing model only in that exact form;
// a numeric code is read as the HTTP status it mirrors.
func modelUnavailableCodeValue(value gjson.Result) bool {
	if !activeConflictValue(value) {
		return true
	}
	text := strings.TrimSpace(value.String())
	if status, err := strconv.Atoi(text); err == nil {
		return !permanentClientStatus(status)
	}
	return modelUnavailableCode.MatchString(text)
}

// A flag is raised when the value asserts its key instead of describing
// something else, so a compound key cannot smuggle a signal past the exact
// names: "true", 1, and "1" raise it, a word or a path does not.
func raisedFlag(value gjson.Result) bool {
	switch value.Type {
	case gjson.True:
		return true
	case gjson.Number:
		return value.Num != 0
	case gjson.String:
		flag, err := strconv.ParseBool(strings.TrimSpace(value.Str))
		return err == nil && flag
	}
	return false
}

// Compound keys spell one signal in snake, camel, or hyphen case.
func keyWords(key string) []string {
	var spaced strings.Builder
	spaced.Grow(len(key) + 4)
	for i := 0; i < len(key); i++ {
		switch c := key[i]; {
		case c >= 'A' && c <= 'Z':
			if i > 0 {
				spaced.WriteByte(' ')
			}
			spaced.WriteByte(c + 'a' - 'A')
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			spaced.WriteByte(c)
		default:
			spaced.WriteByte(' ')
		}
	}
	return strings.Fields(spaced.String())
}

// The key names a conflicting signal and the value turns it on: the key is
// either that signal exactly, or a compound name carrying it as one word with
// a raised flag as its value. Descriptive metadata such as author, authority,
// or authorization_hint names no signal and stays neutral.
func conflictSignal(key string, value gjson.Result) bool {
	if modelUnavailableConflictKey(key) {
		return activeConflictValue(value)
	}
	return raisedFlag(value) && slices.ContainsFunc(keyWords(key), modelUnavailableConflictKey)
}

func activeConflictValue(value gjson.Result) bool {
	switch value.Type {
	case gjson.Null, gjson.False:
		return false
	case gjson.Number:
		return value.Num != 0
	case gjson.String:
		return strings.TrimSpace(value.Str) != ""
	case gjson.JSON:
		return strings.TrimSpace(value.Raw) != "{}" && strings.TrimSpace(value.Raw) != "[]"
	default:
		return true
	}
}

// The whole payload is scanned; depth and node limits fail closed.
func modelUnavailableConflictJSON(root gjson.Result, depth int, budget *int) bool {
	if depth > 8 {
		return true
	}
	conflict := false
	root.ForEach(func(key, value gjson.Result) bool {
		if *budget--; *budget < 0 || conflictSignal(key.Str, value) {
			conflict = true
			return false
		}
		switch {
		case value.IsObject() || value.IsArray():
			conflict = modelUnavailableConflictJSON(value, depth+1, budget)
		case codeField(key.Str):
			conflict = !modelUnavailableCodeValue(value)
		case statusField(key.Str):
			nested, err := strconv.Atoi(strings.TrimSpace(value.String()))
			conflict = err == nil && permanentClientStatus(nested) ||
				modelUnavailableConflict.MatchString(value.String())
		default:
			conflict = modelUnavailableConflict.MatchString(value.String())
		}
		return !conflict
	})
	return conflict
}

func hasTechnicalOutput(root gjson.Result) bool {
	for _, path := range []string{"choices", "output", "output_text", "response.output", "response.output_text"} {
		if root.Get(path).Exists() {
			return true
		}
	}
	return false
}

func modelUnavailableFailure(status int, message string) bool {
	if permanentClientStatus(status) || message == "" {
		return false
	}
	if !gjson.Valid(message) {
		// A payload that opens as JSON but does not parse is truncated or
		// malformed: its unread remainder can hold any signal.
		if strings.HasPrefix(message, "{") || strings.HasPrefix(message, "[") {
			return false
		}
		return modelUnavailableMessage.MatchString(message) && !modelUnavailableConflict.MatchString(message)
	}
	root := gjson.Parse(message)
	// An answer or a tool call in the same payload is output, not a catalog miss.
	if hasTechnicalOutput(root) {
		return false
	}
	budget := 256
	if modelUnavailableConflictJSON(root, 0, &budget) {
		return false
	}
	// The error object as a whole is not proof: its own fields are read above.
	for _, path := range []string{"error.message", "message", "error.code", "code", "error.type", "type"} {
		if modelUnavailableMessage.MatchString(root.Get(path).String()) {
			return true
		}
	}
	return false
}

func technicalFailure(status int, body []byte, err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if chunk, ok := errors.AsType[*streamChunkError](err); ok && chunk.hasPayload {
		return false
	}
	if stream, ok := errors.AsType[*hostStreamStatusError](err); ok {
		if stream.incomplete {
			return false
		}
		status, body = stream.status, stream.body
	}
	message := strings.TrimSpace(string(body))
	if status == 0 {
		message = strings.TrimSpace(err.Error())
		for _, prefix := range []string{"host_callback_error: ", "executor_error: ", "host_error: ", "host_call_failed: "} {
			message = strings.TrimPrefix(message, prefix)
		}
	}
	if modelUnavailableFailure(status, message) {
		return true
	}
	if modelUnavailableMessage.MatchString(message) {
		// The payload claims a missing model and did not qualify above: a
		// conflicting code, raised flag, permanent status, or output shape
		// vetoed it. The transient paths below must not undo that veto.
		return false
	}
	if status != 0 && status != 429 && (status < 500 || status >= 600) {
		return false
	}
	if message == "" {
		return status == 429 || status == 502 || status == 503 || status == 504 || status == 529
	}
	if strings.HasPrefix(message, "{") && gjson.Valid(message) {
		root := gjson.Parse(message)
		if hasTechnicalOutput(root) || stopSignal.MatchString(message) {
			return false
		}
		// CLIProxyAPI can send server_error for a 503. It needs an explicit
		// transient message, and conflicting codes or messages must stop us.
		// The exact OpenAI retry notice with a request ID is that message:
		// accept it only in error.message with type server_error; a code
		// other than server_error or null still vetoes below.
		transient := false
		for _, path := range []string{
			"error.message", "message", "error.code", "error.type", "code", "type",
			"status", "status_code", "statusCode", "error.status", "error.status_code", "error.statusCode",
		} {
			value := root.Get(path).String()
			if value == "" || value == "server_error" || value == "error" {
				continue
			}
			if path == "error.message" && retryableServerErrorMessage.MatchString(value) {
				// The notice is transient only with type server_error and no
				// conflicting code anywhere; transientMessage alone must not
				// rescue a 503 or rate-limit code or a conflicting type.
				if root.Get("error.type").Str != "server_error" ||
					!noticeCodeAllowed(root.Get("error.code")) || !noticeCodeAllowed(root.Get("code")) {
					return false
				}
				transient = true
				continue
			}
			// A timeout code alone doesn't distinguish the upstream from the caller.
			if value == "timeout" && (path == "error.code" || path == "code") {
				msg := root.Get(strings.TrimSuffix(path, "code") + "message").Str
				if strings.EqualFold(msg, "gateway timeout") || strings.EqualFold(msg, "upstream timeout") {
					continue
				}
			}
			if !transientMessage.MatchString(value) {
				return false
			}
			transient = true
		}
		if field := root.Get("error"); field.Type == gjson.String {
			return transientMessage.MatchString(field.Str)
		}
		return transient
	}
	return transientMessage.MatchString(message)
}

// Also veto signals outside the standard fields, e.g. provider filter metadata.
var stopSignal = regexp.MustCompile(`(?i)refus|policy|filter|safety|safeguard|blocked|moderation|sensitive|invalid|auth|forbidden|permission|cancel|deadline|quota|billing|\btool_call|function_call`)

// The exact OpenAI "you can retry" notice, with a real request ID, is the
// upstream's own transient marker for CLIProxyAPI's status-less callbacks.
var retryableServerErrorMessage = regexp.MustCompile(`(?i)^An error occurred while processing your request\. You can retry your request, or contact us through our help center at help\.openai\.com if the error persists\. Please include the request ID ` +
	`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12} in your message\.$`)

// The notice carries no other code: absent, null, or the literal server_error.
func noticeCodeAllowed(code gjson.Result) bool {
	return code.Type == gjson.Null || code.Str == "server_error"
}

// Only these exact JSON null fields are placeholders. Check other keys and
// string values separately so a placeholder cannot hide a real stop signal.
// Reasoning prose is model thinking, not error metadata: the reasoning_content
// string of a choices[].delta or choices[].message, and the delta of a
// response.reasoning_summary_text.delta event, never veto. Other fields do.
func hasStopSignal(root gjson.Result, depth int) bool {
	return hasStopSignalPath(root, depth, "")
}

func hasStopSignalPath(root gjson.Result, depth int, path string) bool {
	if depth > 32 {
		return true
	}
	stop := false
	root.ForEach(func(key, value gjson.Result) bool {
		if value.Type == gjson.Null && (key.Str == "refusal" || key.Str == "safety_identifier") {
			return true
		}
		child := path
		if key.Str != "" {
			child = key.Str
			if path != "" {
				child = path + "." + key.Str
			}
		}
		if value.Type == gjson.String && (child == "choices.delta.reasoning_content" ||
			child == "choices.message.reasoning_content" ||
			child == "delta" && root.Get("type").Str == "response.reasoning_summary_text.delta") {
			return true
		}
		stop = stopSignal.MatchString(key.Str) ||
			value.Type == gjson.String && stopSignal.MatchString(value.Str) ||
			value.Type == gjson.JSON && hasStopSignalPath(value, depth+1, child)
		return !stop
	})
	return stop
}

func emptyTechnicalAnswer(format string, body []byte) bool {
	if format == "" {
		return false
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return true
	}
	if !gjson.ValidBytes(body) {
		return false
	}
	root := gjson.ParseBytes(body)
	if root.Get("error").Type != gjson.Null || root.Get("output_text").String() != "" || hasStopSignal(root, 0) {
		return false
	}
	if format == formatResponses {
		return emptyResponsesOutput(root)
	}
	choices := root.Get("choices")
	if !choices.IsArray() {
		return false
	}
	for _, choice := range choices.Array() {
		if choice.Get("finish_reason").String() != "stop" || !choice.Get("message.content").Exists() ||
			!emptyChatMessage(choice.Get("message")) {
			return false
		}
	}
	return true
}

func emptyChatMessage(msg gjson.Result) bool {
	content := msg.Get("content")
	return msg.IsObject() && !msg.Get("audio").Exists() && !msg.Get("text").Exists() && (content.Type == gjson.Null ||
		content.Type == gjson.String && strings.TrimSpace(content.String()) == "")
}

func emptyResponsesOutput(root gjson.Result) bool {
	output := root.Get("output")
	if !output.IsArray() || root.Get("status").String() != "completed" || root.Get("incomplete_details").Type != gjson.Null ||
		root.Get("error").Type != gjson.Null || root.Get("output_text").String() != "" {
		return false
	}
	for _, item := range output.Array() {
		if item.Get("type").String() == "reasoning" {
			continue
		}
		if item.Get("type").String() != "message" || !item.Get("content").IsArray() {
			return false
		}
		for _, part := range item.Get("content").Array() {
			text := part.Get("text")
			if part.Get("type").String() != "output_text" || text.Type != gjson.String || strings.TrimSpace(text.String()) != "" {
				return false
			}
		}
	}
	return true
}

// Only buffer known prelude events. Unknown or fragmented data commits the
// stream, so a later timeout cannot replay an answer or a tool invocation.
func emptyTechnicalChunk(format string, payload []byte) bool {
	if format == "" {
		return false
	}
	for line := range bytes.Lines(payload) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if line[0] == ':' {
			if stopSignal.Match(line) {
				return false
			}
			continue
		}
		if bytes.HasPrefix(line, []byte("event:")) {
			switch string(bytes.TrimSpace(line[6:])) {
			case "response.created", "response.in_progress", "response.reasoning_summary_text.delta", "response.completed":
			default:
				return false
			}
			continue
		}
		for bytes.HasPrefix(line, []byte("data:")) {
			line = bytes.TrimSpace(line[5:])
		}
		if bytes.Equal(line, []byte("[DONE]")) {
			continue
		}
		if !gjson.ValidBytes(line) {
			return false
		}
		event := gjson.ParseBytes(line)
		if event.Get("error").Type != gjson.Null || hasStopSignal(event, 0) {
			return false
		}
		if format == formatResponses {
			switch event.Get("type").String() {
			case "response.created", "response.in_progress", "response.reasoning_summary_text.delta":
				response := event.Get("response")
				if event.Get("type").Str != "response.reasoning_summary_text.delta" && !response.IsObject() {
					return false
				}
				if output := response.Get("output"); output.Exists() && (!output.IsArray() || output.Get("0").Exists()) {
					return false
				}
				if response.Get("output_text").String() != "" || response.Get("error").Type != gjson.Null {
					return false
				}
			case "response.completed":
				if !emptyResponsesOutput(event.Get("response")) {
					return false
				}
			default:
				return false
			}
			continue
		}
		choices := event.Get("choices")
		if !choices.IsArray() {
			return false
		}
		for _, choice := range choices.Array() {
			delta := choice.Get("delta")
			finish := choice.Get("finish_reason").String()
			if !emptyChatMessage(delta) || delta.Get("content").String() != "" || finish != "" && finish != "stop" {
				return false
			}
		}
	}
	return true
}
