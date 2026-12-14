package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/hugalafutro/model-hotel/internal/debuglog"
	"github.com/hugalafutro/model-hotel/internal/events"
	"github.com/hugalafutro/model-hotel/internal/util"
)

// normalizeFinishReason maps provider-specific finish reasons to
// OpenAI-compatible values. Different providers use different vocabularies:
//
//	Anthropic:  end_turn, max_tokens, stop_sequence, tool_use, refusal
//	Gemini:     STOP, MAX_TOKENS, SAFETY, RECITATION, OTHER, BLOCKED
//	Cohere:     COMPLETE, MAX_TOKENS, STOP_SEQUENCE, ERROR, ERROR_TOXIC
//	DeepSeek:   stop, length, content_filter, tool_calls, insufficient_system_resource
//	xAI:        stop, length, content_filter, tool_calls, insufficient_system_resource
//
// The proxy forwards SSE lines transparently, but when we parse a data line
// for usage/error extraction we also normalize finish_reason so that the
// downstream client sees consistent values.
var finishReasonMap = map[string]string{
	// Anthropic
	"end_turn":      "stop",
	"stop_sequence": "stop",
	"max_tokens":    "length",
	"tool_use":      "tool_calls",
	"refusal":       "content_filter",

	// Gemini / Vertex AI
	"STOP":       "stop",
	"MAX_TOKENS": "length",
	"SAFETY":     "content_filter",
	"RECITATION": "content_filter",
	"BLOCKED":    "content_filter",

	// Cohere
	"COMPLETE":    "stop",
	"ERROR_TOXIC": "content_filter",

	// DeepSeek / xAI
	"insufficient_system_resource": "length",

	// HuggingFace / Together AI
	"eos_token": "stop",
	"eos":       "stop",

	// Bedrock
	"guardrail_intervened": "content_filter",

	// Generic fallbacks
	"FINISH_REASON_UNSPECIFIED": "stop",
}

// normalizeFinishReason returns the OpenAI-compatible finish_reason for the
// given value, or the original value if no mapping exists. This ensures
// downstream clients see consistent finish reasons regardless of provider.
func normalizeFinishReason(reason string) string {
	if mapped, ok := finishReasonMap[reason]; ok {
		return mapped
	}
	return reason
}

// normalizeFinishReasonInChoices normalizes the finish_reason value in the
// first choice of a parsed SSE chunk. It maps provider-specific values (e.g.
// "end_turn", "STOP") to OpenAI-compatible equivalents in-place, and updates
// lastReason with the final value. The model and provider params are included
// in the debug log for traceability. Replaces 3 identical inline blocks.
func normalizeFinishReasonInChoices(choices []map[string]json.RawMessage, lastReason *string, modelID, providerName string) {
	if len(choices) == 0 {
		return
	}
	frRaw, ok := choices[0]["finish_reason"]
	if !ok {
		return
	}
	var frStr string
	if json.Unmarshal(frRaw, &frStr) != nil || frStr == "" {
		return
	}
	normalized := normalizeFinishReason(frStr)
	if normalized != frStr {
		choices[0]["finish_reason"] = json.RawMessage(`"` + normalized + `"`)
		debuglog.Debug("proxy: normalized finish_reason", "original", frStr, "normalized", normalized, "model", modelID, "provider", providerName)
	}
	*lastReason = normalized
}

// extractCacheTokens returns prompt cache hit and miss token counts from a
// Usage struct. It checks three provider-specific fields in precedence order:
// PromptCacheHitTokens (OpenAI), CacheReadInputTokens (Anthropic-native),
// and PromptTokensDetails.CachedTokens (OpenAI nested format).
// Returns (0, 0) when no cache fields are present. Streaming callers should
// guard the assignment (hit > 0 || miss > 0) to avoid zeroing out cache counts
// from an earlier usage chunk; non-streaming callers can assign unconditionally
func extractCacheTokens(u Usage) (hitTokens, missTokens int) {
	// Both members are clamped BEFORE the subtraction, not after it. These land
	// in int4 request-log columns, and an out-of-range figure aborted the whole
	// terminal UPDATE; but subtracting first is its own bug, because the
	// difference is computed in signed arithmetic that wraps. A prompt of
	// MinInt64 beside a cache hit of 5 wrapped to a large POSITIVE miss, which
	// a clamp on the result then rounded down to a plausible-looking ceiling
	// figure. Clamping the inputs makes the subtraction unwrappable.
	prompt := util.ClampTokenCount(u.PromptTokens)
	switch {
	case u.PromptCacheHitTokens > 0:
		hitTokens = util.ClampTokenCount(u.PromptCacheHitTokens)
	case u.CacheReadInputTokens > 0:
		hitTokens = util.ClampTokenCount(u.CacheReadInputTokens)
	case u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0:
		hitTokens = util.ClampTokenCount(u.PromptTokensDetails.CachedTokens)
	default:
		return 0, 0
	}
	return hitTokens, max(0, prompt-hitTokens)
}

// extractCacheWriteTokens returns the prompt tokens a provider wrote into its
// cache on this answer, Anthropic's cache_creation_input_tokens (the only such
// field any provider reports), clamped like every other token figure; 0 when
// absent. They are a subset of the prompt (of the misses when a read was
// reported; a write without a read reports no split) and carry the write
// premium in model.CostUSD.
func extractCacheWriteTokens(u Usage) int {
	return util.ClampTokenCount(max(0, u.CacheCreationInputTokens))
}

// parsedChunk holds the decomposed fields from an SSE data line payload.
// Instead of nesting 5-6 levels of json.Unmarshal checks, parseChunkPayload
// returns all three maps in a single call.
type parsedChunk struct {
	raw     map[string]json.RawMessage
	choices []map[string]json.RawMessage
	delta   map[string]json.RawMessage
}

// parseChunkPayload decomposes an SSE chunk payload into its top-level map,
// choices array, and delta fields. Returns false if any step fails, allowing
// callers to replace 5-6 nested if/unmarshal blocks with a single check.
func parseChunkPayload(payload string) (parsedChunk, bool) {
	var p parsedChunk
	if json.Unmarshal([]byte(payload), &p.raw) != nil {
		return p, false
	}
	choicesRaw, ok := p.raw["choices"]
	if !ok {
		return p, false
	}
	if json.Unmarshal(choicesRaw, &p.choices) != nil || len(p.choices) == 0 {
		return p, false
	}
	deltaRaw, ok := p.choices[0]["delta"]
	if !ok {
		return p, false
	}
	if json.Unmarshal(deltaRaw, &p.delta) != nil {
		return p, false
	}
	return p, true
}

// parseAccumulatedError extracts a human-readable message from accumulated SSE
// error bytes: one line the gateway saw begin with {"error" and could not
// parse, because the provider cut it short.
//
// It reads only the "error" member, never the rest of the frame. Returning the
// raw bytes was how the model's own answer reached request_logs.error_message:
// a stream cut mid-frame on a provider that puts "error" first hands this
// function a fragment like {"error":null,"choices":[{"delta":{"content":"…
// and the whole thing was recorded.
//
// A member that decoded whole is judged by the same emptiness rule as everywhere
// else, so a relay's no-error stamp — false, 0, {}, an all-zero struct — does
// not fail a request merely because the frame around it was truncated.
func parseAccumulatedError(data []byte) string {
	member, complete := accumulatedErrorMember(data)
	if len(member) == 0 {
		return ""
	}
	if complete {
		if !util.ValueCarries(member) {
			return ""
		}
		return util.ErrorMemberMessage(member)
	}
	return string(member)
}

// accumulatedErrorMember returns the bytes of the "error" member of a fragment
// the accumulator collected, and whether they decode as a whole JSON value.
//
// It walks the object key by key rather than assuming a position, and every
// other key's value is decoded and thrown away. Two rules keep another key's
// value from ever being returned as the member:
//
//   - a decode failure on a key that is not "error" ends the walk with nothing;
//   - a decode failure on "error" itself yields the remaining bytes ONLY when
//     the input simply ran out (an unexpected EOF). Any other failure means the
//     value is malformed rather than incomplete — a raw tab or an ANSI escape
//     inside the provider's error string is enough, and JSON forbids both
//     unescaped — and the bytes after it are then the REST OF THE FRAME, which
//     is how the model's answer got into the log in the first place. There is
//     no message worth salvaging at that price.
//
// The last "error" wins, matching what json.Unmarshal does with a duplicate key
// everywhere else this member is read.
func accumulatedErrorMember(data []byte) (member []byte, complete bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, false
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return member, complete
		}
		key, _ := keyTok.(string)
		// Offset of the colon that follows the key; the value begins after it.
		valueStart := dec.InputOffset()
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			if key != "error" || !errors.Is(err, io.ErrUnexpectedEOF) {
				return member, complete
			}
			// The member is where the bytes ran out. Nothing else can have
			// started, so the remainder is the member and nothing more.
			rest := bytes.TrimSpace(data[valueStart:])
			rest = bytes.TrimSpace(bytes.TrimPrefix(rest, []byte(":")))
			if len(rest) == 0 {
				return member, complete
			}
			return rest, false
		}
		if key == "error" {
			member, complete = value, true
		}
	}
	return member, complete
}

func generateRequestHash() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// recordTokenUsage charges a completed request's token total against every
// budget that applies to it: the TPM limiter's minute budget and, when the
// request came in on a virtual key, that key's usage counter. On a counter
// failure it publishes a tokens.error event for the frontend toast system.
//
// This is the completion half of the TPM limiter's
// admit-on-past-consumption / debit-on-completion scheme, so which bucket gets
// charged must match which bucket admission reserved from:
//
//   - a keyed request (/v1) debits by key hash, and Debit reaches the owner's
//     aggregate bucket itself through the association recorded at admission;
//   - a keyless request (admin chat, session-authenticated) has no key bucket
//     and debits the owner's bucket directly.
//
// The two are exclusive on purpose: running both would charge an owner twice.
func (h *Handler) recordTokenUsage(vkHash string, logData *requestLogData, promptTokens, completionTokens, reasoningTokens int) {
	// The charge is where provider figures become gateway state, so it is
	// where they are policed, whatever path decoded them. The readers clamp
	// too, so the log row and the charge agree; this is the fence a future
	// reader cannot skip. The total is capped as well: two clamped members
	// cannot wrap, but the cap keeps one response's charge inside the bound
	// the members were held to.
	// Reasoning is not added: providers report it inside completion_tokens
	// (completion_tokens_details.reasoning_tokens is a breakdown, not an extra
	// count), so adding it charged a reasoning model's thinking twice.
	promptTokens, completionTokens, _ = sanitizeUsageCounts(promptTokens, completionTokens, reasoningTokens)
	totalTokens := min(promptTokens+completionTokens, util.MaxSaneTokenCount)
	if h.tpmLimiter != nil {
		switch {
		case vkHash != "":
			h.tpmLimiter.Debit(vkHash, logData.ownerUserID, totalTokens)
		default:
			h.tpmLimiter.DebitUser(logData.ownerUserID, totalTokens)
		}
	}
	if vkHash == "" {
		// No key row to meter: the virtual_keys usage counter is keyed by hash,
		// and admin chat has no key. The TPM debit above is the whole job here.
		return
	}
	tokCtx, tokCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer tokCancel()
	if err := h.virtualKeyRepo.AddTokens(tokCtx, vkHash, totalTokens); err != nil {
		keyLabel := vkHash
		if logData.virtualKeyName != "" {
			keyLabel = logData.virtualKeyName
		}
		events.Publish(events.Event{
			Type:     "tokens.error",
			Severity: "error",
			Source:   "proxy",
			Message:  fmt.Sprintf("Token counting failed for key %q", keyLabel),
			Metadata: map[string]any{"error": err.Error(), "key": keyLabel},
		})
	}
}

// writeSSEDataChunk writes an SSE "data: <payload>\n\n" sequence to w,
// updating bytesWritten with the number of bytes written. Returns an error
// if any write fails. The caller is responsible for flushing and setting
// skipNextEmptyLine/written flags. Replaces 4 identical inline write blocks.
func writeSSEDataChunk(w io.Writer, payload []byte, bytesWritten *int64) error {
	n, err := w.Write([]byte("data: "))
	*bytesWritten += int64(n)
	if err != nil {
		return err
	}
	n, err = w.Write(payload)
	*bytesWritten += int64(n)
	if err != nil {
		return err
	}
	n, err = w.Write([]byte("\n\n"))
	*bytesWritten += int64(n)
	return err
}

// breakerAction represents the circuit-breaker recording decision for a
// given upstream HTTP status code.
type breakerAction int

const (
	// breakerActionFailure records a failure (provider is unhealthy).
	breakerActionFailure breakerAction = iota
	// breakerActionNoOp does nothing (model-specific client error; provider is
	// alive but rejecting this request). Neither failure nor success — recording
	// success would erase real 5xx history and prematurely close half-open circuits.
	breakerActionNoOp
	// breakerActionSuccess records a success (provider is healthy).
	breakerActionSuccess
)

// servedSuccessStatus reports whether an upstream status is one the gateway
// treats as an answer it served, rather than a failure to route or report.
//
// The 2xx RANGE. 201 and 202 are the ones seen in the wild (relays and
// aggregators), but the rule is the HTTP class rather than a list: a status
// this gateway has never seen is still the provider saying it succeeded, and
// guessing which members of the class are "real" successes is how the split
// this function exists to end got started.
//
// This is the single definition for "did the upstream succeed": the router, the
// circuit breaker, the hedge race, the retirement probe, the Anthropic ingress
// writer, the pass-through families and the MiniMax remap all ask here. What it
// does NOT cover is the separate question of whether a status is the DEFAULT
// one, which is a plain equality test and stays that way. A 201 that was a success to the router and a failure to the
// circuit breaker credited the provider at header time and erased the answer
// verdict — the #805 hole, re-opened on statuses the router had just started
// letting through.
func servedSuccessStatus(statusCode int) bool {
	return statusCode >= 200 && statusCode <= 299
}

// breakerRecordAction determines the circuit-breaker recording action for a
// given upstream HTTP status code. This is the single source of truth for the
// status→breaker mapping and is intended to be table-tested.
//
// Note on 429: this function maps it to a failure, and it is only consulted in
// the failover-eligible branch of ChatCompletions — i.e. when shouldFailover
// already returned true, which for 429 means failover_on_rate_limit is ON. When
// that setting is OFF, a 429 is not failover-eligible and never reaches this
// function; the caller's else branch intentionally records it as a success
// (stay on the rate-limited provider rather than tripping its breaker). The 429
// treatment is therefore consistent with the configured policy, not contradictory.
func breakerRecordAction(statusCode int) breakerAction {
	switch {
	case statusCode == 429 || statusCode >= 500 || statusCode == 401 || statusCode == 403 || statusCode == 402:
		// 429 is two different claims wearing one number: ordinary rate limiting,
		// which is the provider saying it is overloaded, and a plan that does not
		// cover ONE model, which says nothing about the rest of the provider —
		// verified in production, where Z.ai returned 429 for glm-4.7-flashx
		// while glm-5.1 answered 200 on the same provider and the same key.
		//
		// Both charge, and the KEY is what keeps them apart: the charge lands on
		// the model that drew the refusal, so the uncovered model goes dark on
		// its own while glm-5.1 keeps serving. The provider follows only when
		// enough distinct models corroborate (SpanModels), which is what a real
		// provider-wide rate limit produces and what one uncovered model cannot.
		// Reading the phrases to tell the two apart was the previous answer, and
		// it could only ever recognise refusals somebody had already seen.
		//
		// 5xx = server error (provider unhealthy)
		// 401/403 = auth failure (provider-wide bad/expired key)
		// 402 = out of credit (provider-wide billing condition)
		//
		// The provider-wide ones charge one model circuit each too, and reach the
		// provider through the same span: a bad key fails every model it is used
		// for, so the second one to fail indicts the provider.
		return breakerActionFailure
	case statusCode == 404 || statusCode == statusClientClosedRequest:
		// 404 = stale/renamed model (model-specific, not provider health)
		// 499 = client closed request (Nginx convention; not a provider signal)
		return breakerActionNoOp
	default:
		// Any other response (200, 400, etc.) indicates the provider is alive.
		return breakerActionSuccess
	}
}

// estimateTokens converts a byte length of text into a token estimate at the
// conventional 4 bytes per token, rounding up so any delivered text charges at
// least one token. The ratio is tuned for Latin text; multi-byte scripts run
// closer to one token per character and estimate low.
func estimateTokens(textBytes int) int {
	return (textBytes + bytesPerToken - 1) / bytesPerToken
}

// bytesPerToken is the conventional text-to-token ratio the estimates above use.
const bytesPerToken = 4

// isTokenReading reports whether a streamed usage member carries a count worth
// recording: positive and inside the bound. The streaming observers keep an
// earlier reading rather than clamping, because a chunk saying zero, or saying
// something absurd, says nothing about the count a previous chunk reported.
func isTokenReading(n int) bool {
	return n > 0 && n <= util.MaxSaneTokenCount
}

// sanitizeUsageCounts clamps the three members of one usage block.
func sanitizeUsageCounts(promptTokens, completionTokens, reasoningTokens int) (prompt, completion, reasoning int) {
	return util.ClampTokenCount(promptTokens), util.ClampTokenCount(completionTokens), util.ClampTokenCount(reasoningTokens)
}

// clampReportedUsage is sanitizeUsageCounts for the paths that read a
// provider's usage block whole, and it says so when it rewrites one.
//
// The bound exists because an upstream can report a figure the gateway must
// not act on, and an operator who cannot see that happening has a provider
// quietly poisoning their metering with no signal anywhere: a row reading 0 is
// indistinguishable from "the provider omitted the member", and one reading
// the ceiling is indistinguishable from nothing at all, because no honest
// provider produces it. The estimate fallback already announces itself when it
// substitutes; a rewrite is the larger claim and was silent.
//
// One line per response rather than one per member: the members of a block
// are wrong together, and the reported figures are numbers, so the line
// carries no provider text.
func (h *Handler) clampReportedUsage(promptTokens, completionTokens, reasoningTokens int, logData *requestLogData) (prompt, completion, reasoning int) {
	prompt, completion, reasoning = sanitizeUsageCounts(promptTokens, completionTokens, reasoningTokens)
	if prompt != promptTokens || completion != completionTokens || reasoning != reasoningTokens {
		debuglog.Warn("proxy: implausible usage figures from provider, clamped before metering",
			"model", logData.modelID, "provider", logData.providerName,
			"reported_prompt", promptTokens, "reported_completion", completionTokens, "reported_reasoning", reasoningTokens,
			"recorded_prompt", prompt, "recorded_completion", completion, "recorded_reasoning", reasoning,
			"ceiling", util.MaxSaneTokenCount)
	}
	return prompt, completion, reasoning
}

// minPassthroughTokens is the floor chargePassthroughUsage applies to a
// pass-through request that was delivered but whose prompt sizes to nothing. It exists because the multipart
// families (speech-to-text, image edits and variations) carry their payload as
// an uploaded file, which is deliberately not measured, and their only promptable
// field is optional or absent — so the honest estimate is zero and the request
// would otherwise be free.
//
// One token, not a guess at the upload's real cost. Anything proportional to
// file bytes would invent a charge: audio is billed by duration and images by
// dimension, neither of which a byte count approximates. The floor's job is to
// stop a served request metering as nothing, so it reaches tokens_used and the
// TPM bucket at all; a provider that reports real usage always displaces it.
//
// It does NOT reach the request log, which continues to report only what the
// provider measured, so a metered-by-floor request still shows 0 tokens there.
// That is the same split the chat and streaming estimates keep.
const minPassthroughTokens = 1

// estimateMissingUsage fills in token counts the provider did not report, so a
// request that delivered output is always charged against the TPM budget and
// the key's tokens_used counter. Usage arrives in the LAST chunk of an OpenAI
// stream, so a client that disconnects after the content but before it (the
// upstream request is cancelled with the client, the chunk never arrives) or a
// provider that omits usage altogether would otherwise meter as zero while the
// provider bills the operator for the real tokens.
//
// Each side is estimated independently and only when it is missing: a native
// Anthropic stream reports input_tokens up front and output_tokens at the end,
// so a truncated one keeps its reported prompt and estimates only the output.
// Nothing is estimated when no output was delivered (a stream that failed
// before its first token is charged by rejectStreamPrompt, never here), and
// the request log keeps the provider's figures:
// estimates charge the quota, they are not reported as measured usage, and
// the row's price carries them as an increment (see estimatedPrompt).
func estimateMissingUsage(promptTokens, completionTokens, reasoningTokens int, logData *requestLogData, deliveredBytes int) (prompt, completion, reasoning int) {
	reportedPrompt, reportedCompletion := promptTokens, completionTokens
	defer func() {
		logData.estimatedPrompt, logData.estimatedCompletion = prompt-reportedPrompt, completion-reportedCompletion
	}()
	// Reasoning is part of completion, so completion alone says whether the
	// provider reported any output.
	if deliveredBytes == 0 || (promptTokens > 0 && completionTokens > 0) {
		return promptTokens, completionTokens, reasoningTokens
	}
	promptEstimated, completionEstimated := promptTokens == 0, completionTokens == 0
	if promptEstimated {
		promptTokens = estimateTokens(logData.promptTextBytes)
	}
	if completionEstimated {
		// Never below the reasoning the provider did report: reasoning is a
		// share of completion, and an estimate under it would break that.
		completionTokens = max(estimateTokens(deliveredBytes), reasoningTokens)
	}
	debuglog.Info("proxy: charging estimated tokens for usage the provider did not report", "model", logData.modelID, "provider", logData.providerName, "prompt_estimated", promptEstimated, "completion_estimated", completionEstimated, "prompt_text_bytes", logData.promptTextBytes, "delivered_bytes", deliveredBytes, "prompt_tokens", promptTokens, "completion_tokens", completionTokens, "reasoning_tokens", reasoningTokens)
	return promptTokens, completionTokens, reasoningTokens
}

// passthroughPromptTextBytes sizes the prompt text of a multimodal pass-through
// request body, the way promptTextBytes does for a chat body. Those endpoints
// carry no "messages", so promptTextBytes sizes every one of them as zero and
// any estimate derived from it is silently no charge at all.
//
// Only text is counted, never a file or a blob: an audio upload or a base64
// image is orders of magnitude larger than the tokens it costs, and sizing it
// by bytes would invent a colossal charge. That is the same rule promptTextBytes
// applies when it skips image_url and input_audio parts.
//
// Embeddings input may also arrive pre-tokenised as arrays of token ids. Those
// are a token count already, so they are converted back to the byte scale the
// caller divides by (bytesPerToken) rather than measured as JSON text, which
// would charge for the digits.
func passthroughPromptTextBytes(body []byte, endpointType string) int {
	switch endpointType {
	case endpointTypeEmbeddings:
		return embeddingsInputBytes(body)
	case endpointTypeRerank:
		var req struct {
			Query     string   `json:"query"`
			Documents []string `json:"documents"`
		}
		if json.Unmarshal(body, &req) != nil {
			return 0
		}
		n := len(req.Query)
		for _, d := range req.Documents {
			n += len(d)
		}
		return n
	case endpointTypeDecisions:
		// A decisions request's text is the state it asks about and the
		// questions asked of it, sized as written: both are objects of text.
		// A batch carries the same pair once per named entry under "states"
		// and has no top-level pair. Images and videos, inline under "images"
		// and "videos" or by reference under "assets", are not counted.
		type decisionText struct {
			State     json.RawMessage `json:"state"`
			Questions json.RawMessage `json:"questions"`
		}
		var req struct {
			decisionText
			States map[string]decisionText `json:"states"`
		}
		if json.Unmarshal(body, &req) != nil {
			return 0
		}
		n := len(req.State) + len(req.Questions)
		for _, entry := range req.States {
			n += len(entry.State) + len(entry.Questions)
		}
		return n
	case endpointTypeImage, endpointTypeTTS:
		// Image generation prompts and text-to-speech input are both a single
		// text field; TTS uses "input", images use "prompt".
		var req struct {
			Prompt string `json:"prompt"`
			Input  string `json:"input"`
		}
		if json.Unmarshal(body, &req) != nil {
			return 0
		}
		return len(req.Prompt) + len(req.Input)
	case endpointTypeMusic:
		// A music request's text is its caption and lyrics.
		var req struct {
			Caption string `json:"caption"`
			Lyrics  string `json:"lyrics"`
		}
		if json.Unmarshal(body, &req) != nil {
			return 0
		}
		return len(req.Caption) + len(req.Lyrics)
	default:
		// Multipart families (speech-to-text, image edits) carry their payload
		// as an uploaded file, which has no honest text size, so they are left
		// unsized rather than guessed at.
		return 0
	}
}

// embeddingsInputBytes sizes an embeddings "input", which the OpenAI schema
// allows as a string, an array of strings, an array of token ids, or an array of
// token-id arrays.
func embeddingsInputBytes(body []byte) int {
	var req struct {
		Input json.RawMessage `json:"input"`
	}
	if json.Unmarshal(body, &req) != nil || len(req.Input) == 0 {
		return 0
	}
	var text string
	if json.Unmarshal(req.Input, &text) == nil {
		return len(text)
	}
	var texts []string
	if json.Unmarshal(req.Input, &texts) == nil {
		n := 0
		for _, t := range texts {
			n += len(t)
		}
		return n
	}
	// Pre-tokenised: a flat token array, or one array per input.
	var tokens []int
	if json.Unmarshal(req.Input, &tokens) == nil {
		return len(tokens) * bytesPerToken
	}
	var batches [][]int
	if json.Unmarshal(req.Input, &batches) == nil {
		n := 0
		for _, b := range batches {
			n += len(b)
		}
		return n * bytesPerToken
	}
	return 0
}

// promptTextBytes sizes the prompt text of an OpenAI-shaped request body: the
// message text (string content and text parts) plus the tool definitions. It
// deliberately skips image_url and input_audio parts, which are base64 blobs
// roughly a thousand times larger than the handful of tokens they cost; sizing
// those by bytes would turn one vision request into a phantom multi-million
// token charge. A body that does not parse sizes as zero.
func promptTextBytes(body []byte) int {
	var req struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Tools json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(body, &req) != nil {
		return 0
	}
	n := len(req.Tools)
	for _, m := range req.Messages {
		var text string
		if json.Unmarshal(m.Content, &text) == nil {
			n += len(text)
			continue
		}
		var parts []struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(m.Content, &parts) == nil {
			for _, p := range parts {
				n += len(p.Text)
			}
		}
	}
	return n
}

// chatAnswerBytes sizes the output of a non-streaming answer (content,
// reasoning in any of the provider spellings, and tool calls), the delivered
// output estimateMissingUsage works from.
func chatAnswerBytes(out ChatCompletionResponse) int {
	n := 0
	for _, choice := range out.Choices {
		msg := choice.Message
		switch c := msg.Content.(type) {
		case string:
			n += len(c)
		case []any:
			for _, part := range c {
				if m, ok := part.(map[string]any); ok {
					if text, ok := m["text"].(string); ok {
						n += len(text)
					}
				}
			}
		}
		n += len(msg.ReasoningContent) + len(msg.Reasoning)
		for _, rd := range msg.ReasoningDetails {
			n += len(rd.Text)
		}
		for _, tc := range msg.ToolCalls {
			n += len(tc.Function.Name) + len(tc.Function.Arguments)
		}
	}
	return n
}

// tokensPerSecond is the generation rate a completed request is logged with:
// output tokens over the time after the first token, falling back to the whole
// duration when generation time is negligible (non-streaming, where TTFT is
// nearly the whole request) so a rate is not absurd. ttftMs is the true
// first-token time when a probe measured it, the response header time
// otherwise.
func tokensPerSecond(outputTokens int, totalMs, ttftMs float64) float64 {
	if outputTokens <= 0 {
		return 0
	}
	generation := totalMs - ttftMs
	if generation >= max(1.0, totalMs*0.05) {
		return float64(outputTokens) / generation * 1000
	}
	if totalMs > 0 {
		return float64(outputTokens) / totalMs * 1000
	}
	return 0
}

// reserialize writes delta back into the chunk and re-encodes it: the three
// stream transforms all end this way. finish_reason is normalized on the way
// out so non-standard values ("end_turn", "STOP") map to OpenAI equivalents
// even on a chunk a transform already rewrote.
func (p parsedChunk) reserialize(delta any, lastFinishReason *string, logData *requestLogData) []byte {
	newDelta, _ := json.Marshal(delta)
	p.choices[0]["delta"] = json.RawMessage(newDelta)
	normalizeFinishReasonInChoices(p.choices, lastFinishReason, logData.modelID, logData.providerName)
	newChoices, _ := json.Marshal(p.choices)
	p.raw["choices"] = json.RawMessage(newChoices)
	newPayload, _ := json.Marshal(p.raw)
	return newPayload
}
