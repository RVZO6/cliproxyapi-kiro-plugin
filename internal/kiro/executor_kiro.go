package kiro

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"

	"github.com/xiaokui-dev/cliproxyapi-kiro-plugin/internal/hostapi"
	"github.com/xiaokui-dev/cliproxyapi-kiro-plugin/internal/wire"
)

const generateURLTemplate = "https://q.%s.amazonaws.com/generateAssistantResponse"

// maxEmptyResponseAttempts bounds retries when Kiro returns HTTP 200 with no
// content and no tool calls. Upstream occasionally goes silent for a given
// conversation; a fresh conversationId on the next attempt usually recovers.
const maxEmptyResponseAttempts = 3

// executorRequest mirrors the host's rpcExecutorRequest: the embedded
// ExecutorRequest (PascalCase) plus stream_id / host_callback_id.
type executorRequest struct {
	pluginapi.ExecutorRequest
	StreamID       string `json:"stream_id,omitempty"`
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

// kiroExecResult holds the aggregated assistant output and the context needed to
// render either a non-streaming message or an SSE stream.
type kiroExecResult struct {
	text           string
	calls          []toolCall
	model          string
	requestPayload []byte
	sourceFormat   string
	outputFormat   string
}

// fetchKiroEvents runs the shared request path: build the conversationState
// body, send it via host.http.do, decode the event-stream response, and
// aggregate it. When the upstream returns a completely empty result (no text,
// no tool calls) it retries with a fresh request up to maxEmptyResponseAttempts.
// Returns (result, nil, nil) on success, (nil, an error envelope, nil) for a
// credential/upstream error already encoded as an envelope, or (nil, nil, err)
// for an internal error.
func fetchKiroEvents(request []byte) (*kiroExecResult, []byte, error) {
	var req executorRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, nil, errUnmarshal
	}

	var creq claudeRequest
	if errUnmarshal := json.Unmarshal(req.Payload, &creq); errUnmarshal != nil {
		return nil, nil, fmt.Errorf("decode claude request: %w", errUnmarshal)
	}

	var cred kiroCredential
	if errUnmarshal := json.Unmarshal(req.StorageJSON, &cred); errUnmarshal != nil {
		return nil, nil, fmt.Errorf("decode kiro credential: %w", errUnmarshal)
	}
	if strings.TrimSpace(cred.AccessToken) == "" {
		return nil, wire.ErrorStatus("invalid_credential", "kiro credential has no accessToken", http.StatusUnauthorized), nil
	}

	model := firstNonEmptyStr(req.Model, creq.Model)
	// 请求头携带 accessToken,故端点主机必须由校验过的 region 推导。
	region, errRegion := resolveRegion(cred.Region, cred.IDCRegion)
	if errRegion != nil {
		return nil, wire.ErrorStatus("invalid_credential", "invalid kiro credential region: "+errRegion.Error(), http.StatusBadRequest), nil
	}
	url, errURL := safeEndpoint(generateURLTemplate, region, "")
	if errURL != nil {
		return nil, wire.ErrorStatus("invalid_credential", "invalid kiro endpoint: "+errURL.Error(), http.StatusBadRequest), nil
	}

	rawCred := cred
	cred.ProfileArn = resolveProfileArn(cred, req.HostCallbackID, region)

	// Normalize once; retries reuse the safe images but get fresh conversation IDs.
	cwReq, maps := buildCodeWhispererRequest(creq, model, cred)
	if err := normalizeCWImages(cwReq); err != nil {
		return nil, wire.ErrorStatus("invalid_image", err.Error(), http.StatusBadRequest), nil
	}
	var lastResult *kiroExecResult
	for attempt := 0; attempt < maxEmptyResponseAttempts; attempt++ {
		// Rebuild each attempt so a retry carries a fresh conversationId.
		if attempt > 0 {
			fresh, _ := buildCodeWhispererRequest(creq, model, cred)
			cwReq.ConversationState.ConversationID = fresh.ConversationState.ConversationID
		}
		cwBody, errMarshal := json.Marshal(cwReq)
		if errMarshal != nil {
			return nil, nil, fmt.Errorf("encode codewhisperer request: %w", errMarshal)
		}

		resp, errDo := kiroHTTPDo(hostapi.HTTPRequest{
			HostCallbackID: req.HostCallbackID,
			Method:         http.MethodPost,
			URL:            url,
			Headers:        kiroRequestHeaders(cred),
			Body:           cwBody,
		})
		if errDo != nil {
			return nil, wire.ErrorStatus("upstream_error", errDo.Error(), http.StatusBadGateway), nil
		}
		if kind := sharedProfileKind(rawCred); kind != "" && profileArnRejected(resp.StatusCode, resp.Body) {
			// The shared ARN may have changed: try the ones in Kiro's public bundle.
			for _, candidate := range sharedProfileArnCandidates(req.HostCallbackID, region, cwReq.ProfileArn) {
				cwReq.ProfileArn = candidate
				body, errBody := json.Marshal(cwReq)
				if errBody != nil {
					break
				}
				retry, errRetry := kiroHTTPDo(hostapi.HTTPRequest{
					HostCallbackID: req.HostCallbackID,
					Method:         http.MethodPost,
					URL:            url,
					Headers:        kiroRequestHeaders(cred),
					Body:           body,
				})
				if errRetry == nil && retry != nil && retry.StatusCode >= 200 && retry.StatusCode < 300 {
					rememberSharedArn(kind, candidate)
					cred.ProfileArn = candidate
					resp = retry
					break
				}
			}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			// Propagate the upstream status verbatim. We deliberately do NOT remap the
			// token-expired 403 to 401: a 401 marks the auth as an unauthorized failure
			// (hasUnauthorizedAuthFailure) and permanently blocks the host's auto-refresh
			// loop. Token freshness is kept proactively via NextRefreshAfter (set at
			// parse/refresh time), so a healthy credential never reaches this branch.
			return nil, wire.ErrorStatus("upstream_status", fmt.Sprintf("kiro generateAssistantResponse HTTP %d: %s", resp.StatusCode, truncate(string(resp.Body), 300)), resp.StatusCode), nil
		}

		text, calls := aggregateEvents(parseEventStreamFrames(resp.Body), maps)
		lastResult = &kiroExecResult{
			text:           text,
			calls:          calls,
			model:          model,
			requestPayload: req.Payload,
			sourceFormat:   originalClientFormat(req),
			outputFormat:   req.Format,
		}
		if strings.TrimSpace(text) != "" || len(calls) > 0 {
			return lastResult, nil, nil
		}
		// Empty result: retry with a fresh request unless attempts are exhausted.
	}

	// All attempts came back empty; return the last (empty) result so the client
	// receives a valid, empty message rather than an error that would penalize
	// the credential.
	return lastResult, nil, nil
}

func originalClientFormat(req executorRequest) string {
	// The host rewrites SourceFormat to the plugin's native input format
	// during preparation. OriginalRequest retains the actual client envelope.
	var original map[string]json.RawMessage
	if json.Unmarshal(req.OriginalRequest, &original) == nil {
		if _, responses := original["input"]; responses {
			return "openai-response"
		}
	}
	return req.SourceFormat
}

// executeKiro handles a non-streaming request and returns an aggregated message.
func executeKiro(request []byte) ([]byte, error) {
	res, errEnv, err := fetchKiroEvents(request)
	if err != nil {
		return nil, err
	}
	if errEnv != nil {
		return errEnv, nil
	}

	return renderKiroNonStreamResponse(res)
}

func renderKiroNonStreamResponse(res *kiroExecResult) ([]byte, error) {
	if res.outputFormat == "openai" {
		payload, err := json.Marshal(buildOpenAIChatResponse(res, false))
		if err != nil {
			return nil, err
		}
		return wire.OK(pluginapi.ExecutorResponse{Payload: payload, Headers: http.Header{"Content-Type": {"application/json"}}})
	}
	// CLIProxyAPI's Claude-to-Responses non-stream translator aggregates SSE,
	// unlike its Messages/Chat translators which consume a Claude JSON message.
	// Feed the expected intermediate representation only for Responses clients.
	if res.sourceFormat == "openai-response" {
		var payload []byte
		for _, chunk := range buildClaudeStreamChunks(res.text, res.calls, res.model, estimateRequestTokens(res.requestPayload)) {
			payload = append(payload, chunk.Payload...)
		}
		return wire.OK(pluginapi.ExecutorResponse{Payload: payload, Headers: http.Header{"Content-Type": {"application/json"}}})
	}
	message := aggregateToClaudeMessage(res.text, res.calls, res.model, res.requestPayload)
	payload, errMarshalResp := json.Marshal(message)
	if errMarshalResp != nil {
		return nil, fmt.Errorf("encode claude response: %w", errMarshalResp)
	}

	return wire.OK(pluginapi.ExecutorResponse{
		Payload: payload,
		Headers: http.Header{"Content-Type": []string{"application/json"}},
	})
}

// executeKiroStream handles a streaming request. It fetches the full upstream
// response, then emits a complete Claude SSE sequence as ordered chunks (the
// host forwards them one by one). End-to-end incremental streaming from upstream
// is a later optimization.
func executeKiroStream(request []byte) ([]byte, error) {
	res, errEnv, err := fetchKiroEvents(request)
	if err != nil {
		return nil, err
	}
	if errEnv != nil {
		return errEnv, nil
	}

	chunks := buildClaudeStreamChunks(res.text, res.calls, res.model, estimateRequestTokens(res.requestPayload))
	if res.outputFormat == "openai" {
		var err error
		chunks, err = buildOpenAIChatStreamChunks(res)
		if err != nil {
			return nil, err
		}
	}
	return wire.OK(executorStreamResponse{
		Headers: map[string][]string{"Content-Type": {"text/event-stream"}},
		Chunks:  chunks,
	})
}

func buildOpenAIChatStreamChunks(res *kiroExecResult) ([]executorStreamChunk, error) {
	payload, err := json.Marshal(buildOpenAIChatResponse(res, true))
	if err != nil {
		return nil, err
	}
	// The host's Chat handler owns SSE framing and the terminal [DONE] marker.
	return []executorStreamChunk{{Payload: payload}}, nil
}

// Chat receives native output so the host need not guess whether a native
// Claude JSON response or an aggregated Claude SSE buffer was returned.
func buildOpenAIChatResponse(res *kiroExecResult, stream bool) map[string]any {
	message := map[string]any{"role": "assistant", "content": res.text}
	finish := "stop"
	if len(res.calls) > 0 {
		finish = "tool_calls"
		calls := make([]any, 0, len(res.calls))
		for i, call := range res.calls {
			item := map[string]any{"id": call.id, "type": "function", "function": map[string]any{"name": call.name, "arguments": string(call.input)}}
			if stream {
				item["index"] = i
			}
			calls = append(calls, item)
		}
		message["tool_calls"] = calls
	}
	input := estimateRequestTokens(res.requestPayload)
	output := estimateOutputTokens(res.text, res.calls)
	key, object := "message", "chat.completion"
	if stream {
		key, object = "delta", "chat.completion.chunk"
	}
	return map[string]any{
		"id": randomMessageID(), "object": object, "created": time.Now().Unix(), "model": res.model,
		"choices": []any{map[string]any{"index": 0, key: message, "finish_reason": finish}},
		"usage":   map[string]any{"prompt_tokens": input, "completion_tokens": output, "total_tokens": input + output},
	}
}

// kiroRequestHeaders builds the AWS/KiroIDE headers required by CodeWhisperer.
func kiroRequestHeaders(cred kiroCredential) map[string][]string {
	mid := machineID(cred)
	return map[string][]string{
		"Authorization":               {"Bearer " + cred.AccessToken},
		"Content-Type":                {"application/json"},
		"Accept":                      {"application/json"},
		"amz-sdk-invocation-id":       {uuidV4()},
		"amz-sdk-request":             {"attempt=1; max=3"},
		"x-amzn-codewhisperer-optout": {"true"},
		"x-amzn-kiro-agent-mode":      {"vibe"},
		"x-amz-user-agent":            {fmt.Sprintf("aws-sdk-js/1.0.34 KiroIDE-%s-%s", kiroVersion, mid)},
		"user-agent":                  {fmt.Sprintf("aws-sdk-js/1.0.34 ua/2.1 os/other lang/js md/nodejs#20.11.0 api/codewhispererstreaming#1.0.34 m/E KiroIDE-%s-%s", kiroVersion, mid)},
	}
}
