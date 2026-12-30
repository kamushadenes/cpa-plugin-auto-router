package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kamushadenes/cpa-plugin-auto-router/internal/decide"
	"github.com/kamushadenes/cpa-plugin-auto-router/internal/notice"
	"github.com/kamushadenes/cpa-plugin-auto-router/internal/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type hostModelExecutionRequest struct {
	pluginapi.HostModelExecutionRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type pluginStreamLifecycle struct {
	mu             sync.Mutex
	active         int
	closing        bool
	streams        map[string]struct{}
	closingStreams int
	done           chan struct{}
	doneOnce       bool
}

func newPluginStreamLifecycle() *pluginStreamLifecycle {
	return &pluginStreamLifecycle{streams: make(map[string]struct{}), done: make(chan struct{})}
}

var (
	streamLifecycle = newPluginStreamLifecycle()
	hostCall        = callHost
)

func finishPluginShutdownLocked() {
	if streamLifecycle.closing && streamLifecycle.active == 0 && streamLifecycle.closingStreams == 0 && !streamLifecycle.doneOnce {
		close(streamLifecycle.done)
		streamLifecycle.doneOnce = true
	}
}

func beginPluginStream() bool {
	streamLifecycle.mu.Lock()
	defer streamLifecycle.mu.Unlock()
	if streamLifecycle.closing {
		return false
	}
	streamLifecycle.active++
	return true
}

func endPluginStream() {
	streamLifecycle.mu.Lock()
	defer streamLifecycle.mu.Unlock()
	if streamLifecycle.active > 0 {
		streamLifecycle.active--
	}
	finishPluginShutdownLocked()
}

func finishPluginHostStreamClose(streamID string) {
	_ = closeHostModelStream(streamID)
	streamLifecycle.mu.Lock()
	if streamLifecycle.closingStreams > 0 {
		streamLifecycle.closingStreams--
	}
	finishPluginShutdownLocked()
	streamLifecycle.mu.Unlock()
}

func registerPluginHostStream(streamID string) bool {
	streamID = strings.TrimSpace(streamID)
	if streamID == "" {
		return false
	}
	streamLifecycle.mu.Lock()
	if streamLifecycle.closing {
		streamLifecycle.closingStreams++
		streamLifecycle.mu.Unlock()
		go finishPluginHostStreamClose(streamID)
		return false
	}
	streamLifecycle.streams[streamID] = struct{}{}
	streamLifecycle.mu.Unlock()
	return true
}

func closeRegisteredPluginHostStream(streamID string) {
	streamID = strings.TrimSpace(streamID)
	if streamID == "" {
		return
	}
	streamLifecycle.mu.Lock()
	_, owned := streamLifecycle.streams[streamID]
	if owned {
		delete(streamLifecycle.streams, streamID)
	}
	streamLifecycle.mu.Unlock()
	if owned {
		_ = closeHostModelStream(streamID)
	}
}

func beginPluginShutdown() <-chan struct{} {
	streamLifecycle.mu.Lock()
	streamLifecycle.closing = true
	streams := make([]string, 0, len(streamLifecycle.streams))
	for streamID := range streamLifecycle.streams {
		streams = append(streams, streamID)
		delete(streamLifecycle.streams, streamID)
	}
	streamLifecycle.closingStreams += len(streams)
	finishPluginShutdownLocked()
	done := streamLifecycle.done
	streamLifecycle.mu.Unlock()
	for _, streamID := range streams {
		go finishPluginHostStreamClose(streamID)
	}
	return done
}

// ponytail: fixed 10s drain ceiling; host callbacks have no cancellation contract.
const pluginShutdownDrainTimeout = 10 * time.Second

func waitPluginShutdown(done <-chan struct{}) {
	timer := time.NewTimer(pluginShutdownDrainTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func execute(raw []byte) ([]byte, error) {
	var req rpcExecutorRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if alias, ok := directAlias(loadedConfig(), stripThinkingSuffix(req.Model)); ok {
		if alias.technical {
			return executeTechnical(req, alias)
		}
		return executeRefusal(req, alias)
	}
	stats.tagTrace(req.Metadata, traceTag{router: true})
	decision, routeCtx, generation, err := decisionForExecutorWithContext(req)
	if err != nil {
		return errorEnvelope("executor_error", err.Error()), nil
	}
	failed := make([]string, 0, maxHostAttempts-1)
	failedSet := make(map[string]bool, maxHostAttempts-1)
	var lastErr error
	for attempt := range maxHostAttempts {
		model := routedModel(decision)
		responseRaw, callErr := hostCall(pluginabi.MethodHostModelExecute, hostModelExecutionRequest{
			HostModelExecutionRequest: pluginapi.HostModelExecutionRequest{
				EntryProtocol:  req.SourceFormat,
				ExitProtocol:   req.SourceFormat,
				Model:          model,
				Stream:         false,
				Body:           retryBody(req, failed, decision, routeCtx),
				Headers:        req.Headers,
				Query:          req.Query,
				Alt:            req.Alt,
				ForcedProvider: decision.Provider,
			},
			HostCallbackID: req.HostCallbackID,
		})
		if callErr != nil {
			lastErr = callErr
			if !(retryableHostFailure(0, callErr) || forcedRouteAbsent(decision.Provider, callErr)) || attempt+1 == maxHostAttempts {
				return errorEnvelope("executor_error", callErr.Error()), nil
			}
		} else {
			var hostResponse pluginapi.HostModelExecutionResponse
			if err := json.Unmarshal(responseRaw, &hostResponse); err != nil {
				return errorEnvelope("executor_error", "invalid host model response"), nil
			}
			if hostResponse.StatusCode < http.StatusBadRequest {
				persistEffectiveSession(req, decision, generation)
				headers := cloneHeaders(hostResponse.Headers)
				if headers == nil {
					headers = make(http.Header)
				}
				if headers.Get("Content-Type") == "" {
					headers.Set("Content-Type", contentTypeFor(req.SourceFormat, false))
				}
				headers.Set("X-Auto-Router", effectiveRouterHeader(model, decision, failed))
				headers.Set("X-Auto-Router-Tier", decision.Tier)
				if len(failed) > 0 {
					logFailover(req, decision, routeCtx, failed)
				}
				return okEnvelope(pluginapi.ExecutorResponse{Payload: hostResponse.Body, Headers: headers})
			}
			lastErr = fmt.Errorf("host model status %d: %s", hostResponse.StatusCode, string(hostResponse.Body))
			if !(retryableHostFailure(hostResponse.StatusCode, lastErr) || forcedRouteAbsent(decision.Provider, lastErr)) || attempt+1 == maxHostAttempts {
				return errorEnvelope("executor_error", lastErr.Error()), nil
			}
		}

		failed = append(failed, decision.Model)
		failedSet[decision.Model] = true
		next, nextErr := nextFailoverDecision(decision, routeCtx, failedSet)
		if nextErr != nil {
			lastErr = nextErr
			break
		}
		decision = next
	}
	if lastErr == nil {
		lastErr = errors.New("host model execution failed")
	}
	return errorEnvelope("executor_error", lastErr.Error()), nil
}

func executeStream(raw []byte) ([]byte, error) {
	var req rpcExecutorRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if alias, ok := directAlias(loadedConfig(), stripThinkingSuffix(req.Model)); ok {
		return executeAliasStream(req, alias)
	}
	stats.tagTrace(req.Metadata, traceTag{router: true})
	pluginStreamID := strings.TrimSpace(req.StreamID)
	if pluginStreamID == "" {
		return errorEnvelope("executor_error", "stream_id is required for executor.execute_stream"), nil
	}
	if !beginPluginStream() {
		return errorEnvelope("executor_error", "plugin is shutting down"), nil
	}
	decision, routeCtx, generation, err := decisionForExecutorWithContext(req)
	if err != nil {
		endPluginStream()
		return errorEnvelope("executor_error", err.Error()), nil
	}
	failed := make([]string, 0, maxHostAttempts-1)
	failedSet := make(map[string]bool, maxHostAttempts-1)
	var ready hostStreamReady
	var lastErr error
	for attempt := range maxHostAttempts {
		ready, lastErr = openHostStreamVia(context.Background(), req, routedModel(decision), decision.Provider, retryBody(req, failed, decision, routeCtx))
		if lastErr == nil {
			break
		}
		status := 0
		if statusErr, ok := errors.AsType[*hostStreamStatusError](lastErr); ok {
			status = statusErr.status
		}
		if !(retryableHostFailure(status, lastErr) || forcedRouteAbsent(decision.Provider, lastErr)) || attempt+1 == maxHostAttempts {
			closePluginStream(pluginStreamID, lastErr.Error())
			endPluginStream()
			return errorEnvelope("executor_error", lastErr.Error()), nil
		}
		failed = append(failed, decision.Model)
		failedSet[decision.Model] = true
		next, nextErr := nextFailoverDecision(decision, routeCtx, failedSet)
		if nextErr != nil {
			closePluginStream(pluginStreamID, nextErr.Error())
			endPluginStream()
			return errorEnvelope("executor_error", nextErr.Error()), nil
		}
		decision = next
	}
	if lastErr != nil {
		closePluginStream(pluginStreamID, lastErr.Error())
		endPluginStream()
		return errorEnvelope("executor_error", lastErr.Error()), nil
	}
	persistEffectiveSession(req, decision, generation)
	model := routedModel(decision)
	if len(failed) > 0 {
		logFailover(req, decision, routeCtx, failed)
	}
	go func(ready hostStreamReady) {
		defer endPluginStream()
		if err := continueHostStream(context.Background(), ready, pluginStreamID, nil); err != nil {
			closePluginStream(pluginStreamID, err.Error())
			return
		}
		closePluginStream(pluginStreamID, "")
	}(ready)
	headers := http.Header{
		"Content-Type":       []string{contentTypeFor(req.SourceFormat, true)},
		"X-Auto-Router":      []string{effectiveRouterHeader(model, decision, failed)},
		"X-Auto-Router-Tier": []string{decision.Tier},
	}
	return okEnvelope(map[string]any{"headers": headers})
}

func decisionForExecutor(req rpcExecutorRequest) (decide.Decision, error) {
	decision, _, _, err := decisionForExecutorWithContext(req)
	return decision, err
}

func decisionForExecutorWithContext(req rpcExecutorRequest) (decide.Decision, routeContext, uint64, error) {
	key := requestKey(req.SourceFormat, req.Headers, req.OriginalRequest)
	if key != "" {
		if value, ok := pending.LoadAndDelete(key); ok {
			if route, ok := value.(pendingRoute); ok {
				return route.decision, route.context, route.generation, nil
			}
		}
	}
	sid := session.ID(req.Headers, req.OriginalRequest)
	prev, hasPrev, generation := store.Begin(sid)
	request := pluginapi.ModelRouteRequest{
		SourceFormat:   req.SourceFormat,
		RequestedModel: req.Model,
		Headers:        req.Headers,
		Body:           req.OriginalRequest,
		Metadata:       req.Metadata,
	}
	decision, meta, routeCtx, err := decideForWithContext(request, prev, hasPrev)
	if err != nil {
		return decide.Decision{}, routeContext{}, 0, err
	}
	if sid != "" {
		effective := store.Put(sid, generation, decision.State)
		decision, err = reconcileRouteDecision(decision, effective, routeCtx)
		if err != nil {
			return decide.Decision{}, routeContext{}, 0, err
		}
	}
	routeCtx.transitionReason = decision.Reason
	if decision.Reason != "context_overflow_risk" {
		decision.Reason = "reclassified"
		decision.Choice.Reason = "reclassified"
	}
	if _, err := routeResponse(req.HostCallbackID, sid, decision, meta); err != nil {
		return decide.Decision{}, routeContext{}, 0, err
	}
	return decision, routeCtx, generation, nil
}

func persistEffectiveSession(req rpcExecutorRequest, decision decide.Decision, generation uint64) {
	if sid := session.ID(req.Headers, req.OriginalRequest); sid != "" {
		store.Put(sid, generation, decision.State)
	}
}

func routedModel(decision decide.Decision) string {
	model := decision.Model
	if decision.Thinking != "" {
		model += "(" + decision.Thinking + ")"
	}
	return model
}

// ponytail: three host attempts, no retry framework until a real policy needs one.
const maxHostAttempts = 3

// retryBody returns the body for one host attempt. A retry after a transport
// failure carries a failover notice naming the model that just failed. A first
// attempt carries a capability notice only when the router actually moved this
// session to a different model. Otherwise the original body is sent untouched.
func retryBody(req rpcExecutorRequest, failed []string, decision decide.Decision, routeCtx routeContext) []byte {
	if len(failed) > 0 {
		return notice.Inject(req.SourceFormat, req.OriginalRequest,
			notice.Failover(failed[len(failed)-1], decision.Model, "failover"))
	}
	reason := routeCtx.transitionReason
	if reason == "" {
		reason = decision.Reason
	}
	if routeCtx.errorBumped {
		reason = "tool-error-bump"
	}
	if !capabilityTransition(reason) || routeCtx.previousModel == "" || routeCtx.previousModel == decision.Model {
		return req.OriginalRequest
	}
	return notice.Inject(req.SourceFormat, req.OriginalRequest,
		notice.Capability(routeCtx.previousModel, decision.Model, reason))
}

// capabilityTransition reports whether a routing reason means the session moved
// to a different model. "fallback" and "vision-swap" change the model just as an
// escalation does, so they are included. "escalate-thinking" and "keep" hold the
// same model, and the caller's model comparison filters them out anyway.
func capabilityTransition(reason string) bool {
	switch reason {
	case "escalate-tier", "model-gone", "fallback", "vision-swap",
		"context_overflow_risk", "tool-error-bump":
		return true
	default:
		return false
	}
}

type hostStreamReady struct {
	streamID     string
	firstPayload []byte
	done         bool
}

func openHostStream(ctx context.Context, req rpcExecutorRequest, model string, body []byte) (hostStreamReady, error) {
	return openHostStreamVia(ctx, req, model, "", body)
}

// openHostStreamVia opens a host stream; a non-empty provider restricts the host to that
// provider's credentials.
func openHostStreamVia(ctx context.Context, req rpcExecutorRequest, model, provider string, body []byte) (hostStreamReady, error) {
	responseRaw, err := hostCall(pluginabi.MethodHostModelExecuteStream, hostModelExecutionRequest{
		HostModelExecutionRequest: pluginapi.HostModelExecutionRequest{
			EntryProtocol:  req.SourceFormat,
			ExitProtocol:   req.SourceFormat,
			Model:          model,
			Stream:         true,
			Body:           body,
			Headers:        req.Headers,
			Query:          req.Query,
			Alt:            req.Alt,
			ForcedProvider: provider,
		},
		HostCallbackID: req.HostCallbackID,
	})
	if err != nil {
		return hostStreamReady{}, err
	}
	var response pluginapi.HostModelStreamResponse
	if err := json.Unmarshal(responseRaw, &response); err != nil {
		return hostStreamReady{}, err
	}
	if response.StatusCode >= http.StatusBadRequest {
		body, complete := drainHostStreamErrorBody(response.StreamID)
		_ = closeHostModelStream(response.StreamID)
		return hostStreamReady{}, &hostStreamStatusError{status: response.StatusCode, body: body, incomplete: !complete}
	}
	if strings.TrimSpace(response.StreamID) == "" {
		return hostStreamReady{}, errors.New("host model stream has no stream id")
	}
	if !registerPluginHostStream(response.StreamID) {
		return hostStreamReady{}, errors.New("plugin is shutting down")
	}
	for {
		payload, done, err := readHostStreamChunk(response.StreamID)
		if err != nil {
			closeRegisteredPluginHostStream(response.StreamID)
			return hostStreamReady{}, err
		}
		if len(payload) > 0 {
			return hostStreamReady{streamID: response.StreamID, firstPayload: payload, done: done}, nil
		}
		if done {
			return hostStreamReady{streamID: response.StreamID, done: true}, nil
		}
	}
}

// hostStreamStatusError is an error-status stream open. It keeps the numeric
// status so retry classification matches the non-streaming path, and its text
// carries the body like the non-streaming status error.
type hostStreamStatusError struct {
	status     int
	body       []byte
	incomplete bool
}

func (e *hostStreamStatusError) Error() string {
	return fmt.Sprintf("host model status %d: %s", e.status, e.body)
}

// hostStreamErrorBodyMaxBytes caps how much of an error-status stream body is
// read into the open error.
const hostStreamErrorBodyMaxBytes = 64 << 10

// drainHostStreamErrorBody reads the body of an error-status host stream so the
// open error carries it, as the non-streaming status error does. A read error
// ends the body early.
func drainHostStreamErrorBody(streamID string) ([]byte, bool) {
	if strings.TrimSpace(streamID) == "" {
		return nil, true
	}
	var body []byte
	for len(body) < hostStreamErrorBodyMaxBytes {
		payload, done, err := readHostStreamChunk(streamID)
		if err != nil {
			break
		}
		body = append(body, payload...)
		if done {
			return body, true
		}
	}
	return body, false
}

type streamChunkError struct {
	message    string
	hasPayload bool
}

func (e *streamChunkError) Error() string { return e.message }

// readHostStreamChunk reads one chunk from a host model stream.
func readHostStreamChunk(streamID string) ([]byte, bool, error) {
	chunkRaw, err := hostCall(pluginabi.MethodHostModelStreamRead, pluginapi.HostModelStreamReadRequest{StreamID: streamID})
	if err != nil {
		return nil, false, err
	}
	var chunk pluginapi.HostModelStreamReadResponse
	if err := json.Unmarshal(chunkRaw, &chunk); err != nil {
		return nil, false, err
	}
	if chunk.Error != "" {
		return append([]byte(nil), chunk.Payload...), false, &streamChunkError{message: chunk.Error, hasPayload: len(chunk.Payload) > 0}
	}
	return append([]byte(nil), chunk.Payload...), chunk.Done, nil
}

// continueHostStream forwards the rest of a host stream to the client. observe,
// when set, sees every forwarded chunk.
func continueHostStream(ctx context.Context, ready hostStreamReady, pluginStreamID string, observe func([]byte)) error {
	defer closeRegisteredPluginHostStream(ready.streamID)
	if len(ready.firstPayload) > 0 {
		if err := emitPluginStreamChunk(pluginStreamID, ready.firstPayload); err != nil {
			return err
		}
		if observe != nil {
			observe(ready.firstPayload)
		}
	}
	if ready.done {
		return nil
	}
	for {
		payload, done, err := readHostStreamChunk(ready.streamID)
		if err != nil {
			return err
		}
		if len(payload) > 0 {
			if err := emitPluginStreamChunk(pluginStreamID, payload); err != nil {
				return err
			}
			if observe != nil {
				observe(payload)
			}
		}
		if done {
			return nil
		}
	}
}

func nextFailoverDecision(current decide.Decision, routeCtx routeContext, failed map[string]bool) (decide.Decision, error) {
	tb, err := loadedTable()
	if err != nil {
		return decide.Decision{}, err
	}
	difficulty := current.State.Difficulty
	if routeCtx.difficulty != "" {
		difficulty = routeCtx.difficulty
	}
	next, err := decide.Next(decide.Input{
		Table:      tb,
		Category:   routeCtx.category,
		Difficulty: difficulty,
		HasImage:   routeCtx.hasImage,
		EstTokens:  routeCtx.estTokens,
		Available: func(model string) bool {
			return !failed[model]
		},
		Exclude: func(model string) bool {
			return failed[model] || excluded(model)
		},
		Policy: routingPolicy(tb),
	}, current.State, true)
	if err != nil {
		return decide.Decision{}, err
	}
	if next.Model == current.Model || failed[next.Model] {
		return decide.Decision{}, errors.New("no unfailed model available")
	}
	if next.Reason != "context_overflow_risk" {
		next.Reason = "failover"
		next.Choice.Reason = "failover"
	}
	return next, nil
}

func effectiveRouterHeader(model string, decision decide.Decision, failed []string) string {
	if len(failed) == 0 {
		return model + ";" + decision.Reason
	}
	raw, _ := json.Marshal(failed)
	return model + ";failover;failed_from=" + string(raw)
}

func logFailover(req rpcExecutorRequest, decision decide.Decision, routeCtx routeContext, failed []string) {
	category, difficulty := routeCtx.category, routeCtx.difficulty
	if len(routeCtx.factors) > 0 {
		category = decide.Category(routeCtx.factors)
	}
	// difficulty is the effective one, matching the routing decision log.
	reason := "failover"
	if decision.Reason == "context_overflow_risk" {
		reason = decision.Reason
	}
	fields := map[string]any{
		"session":               hashSession(session.ID(req.Headers, req.OriginalRequest)),
		"category":              category,
		"factors":               routeCtx.factors,
		"effort_p":              routeCtx.effortP,
		"effort_mean":           routeCtx.effortMean,
		"difficulty":            difficulty,
		"category_confidence":   routeCtx.categoryConfidence,
		"difficulty_confidence": routeCtx.difficultyConfidence,
		"confidence":            routeCtx.confidence,
		"tier":                  decision.Tier,
		"model":                 decision.Model,
		"thinking":              decision.Thinking,
		"reason":                reason,
		"jev_ms":                routeCtx.jevMillis,
		"est_tokens":            routeCtx.estTokens,
		"context_filtered":      decision.ContextFiltered,
		"failed_from":           append([]string(nil), failed...),
	}
	if decision.Route != "" {
		fields["route"], fields["provider"] = decision.Route, decision.Provider
	}
	payload, _ := json.Marshal(fields)
	hostLog(req.HostCallbackID, "info", string(payload), nil)
	stats.recordDecision(time.Now(), decision.Model, decision.Tier, reason, 0, fields["session"].(string))
}

// forcedRouteAbsent reports that the host found no credential of the forced provider
// for the model (auth_not_found). The route does not exist, so the router moves on to
// the next eligible model instead of failing the request.
func forcedRouteAbsent(provider string, err error) bool {
	return provider != "" && err != nil && strings.Contains(strings.ToLower(err.Error()), "auth_not_found")
}

// ponytail: match transport errors by text on this host version; switch to numeric status if a future host exposes it.
func retryableHostFailure(status int, err error) bool {
	if status == 400 || status == 401 || status == 404 || status == 413 {
		return false
	}
	if status == 429 || status == 502 || status == 503 || status == 529 {
		return true
	}
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{"authentication_error", "invalid_request_error"} {
		if strings.Contains(message, marker) {
			return false
		}
	}
	for _, marker := range []string{
		"rate_limit",
		"overloaded",
		"cooling down",
		"auth_unavailable",
		"status 429",
		"status 502",
		"status 503",
		"status 529",
		"stream closed before",
		"stream stalled",
		"request_timeout",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return strings.Contains(strings.Join(strings.Fields(message), ""), `"type":"api_error"`)
}

func emitPluginStreamChunk(streamID string, payload []byte) error {
	if strings.TrimSpace(streamID) == "" {
		return errors.New("plugin stream id is required")
	}
	_, err := hostCall(pluginabi.MethodHostStreamEmit, rpcStreamEmitRequest{StreamID: streamID, Payload: payload})
	return err
}

func closePluginStream(streamID, errMessage string) {
	if strings.TrimSpace(streamID) == "" {
		return
	}
	_, _ = hostCall(pluginabi.MethodHostStreamClose, rpcStreamCloseRequest{StreamID: streamID, Error: strings.TrimSpace(errMessage)})
}

func closeHostModelStream(streamID string) error {
	if strings.TrimSpace(streamID) == "" {
		return nil
	}
	_, err := hostCall(pluginabi.MethodHostModelStreamClose, pluginapi.HostModelStreamCloseRequest{StreamID: streamID})
	return err
}

func cloneHeaders(src http.Header) http.Header {
	if src == nil {
		return nil
	}
	dst := make(http.Header, len(src))
	for key, values := range src {
		dst[key] = append([]string(nil), values...)
	}
	return dst
}

func contentTypeFor(format string, stream bool) string {
	if stream {
		return "text/event-stream"
	}
	return "application/json"
}
