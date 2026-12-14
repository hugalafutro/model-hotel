package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/hugalafutro/model-hotel/internal/model"
	"github.com/hugalafutro/model-hotel/internal/provider"
)

// TestPassthroughPromptTextBytes_SizesRealBodies is the test the first attempt
// at this fix should have had. That attempt estimated the prompt from
// logData.promptTextBytes, which ingestRequest fills using the CHAT rule: it
// looks for "messages" and "tools", finds neither in any pass-through body, and
// returns zero. The estimate was therefore always zero and the fix charged
// nothing, while a unit test that hand-set promptTextBytes on a fabricated
// logData reported success.
//
// These are the real request shapes, so a regression back to the chat-only
// sizer fails here instead of passing.
func TestPassthroughPromptTextBytes_SizesRealBodies(t *testing.T) {
	for _, tc := range []struct {
		name         string
		endpointType string
		body         string
		want         int
	}{
		{
			name:         "embeddings single string",
			endpointType: endpointTypeEmbeddings,
			body:         `{"model":"text-embedding-3","input":"hello world"}`,
			want:         11,
		},
		{
			name:         "embeddings batch",
			endpointType: endpointTypeEmbeddings,
			body:         `{"model":"text-embedding-3","input":["abcd","efghij"]}`,
			want:         10,
		},
		{
			name:         "embeddings pre-tokenised",
			endpointType: endpointTypeEmbeddings,
			body:         `{"model":"text-embedding-3","input":[1,2,3]}`,
			want:         3 * bytesPerToken,
		},
		{
			name:         "embeddings pre-tokenised batches",
			endpointType: endpointTypeEmbeddings,
			body:         `{"model":"text-embedding-3","input":[[1,2],[3,4,5]]}`,
			want:         5 * bytesPerToken,
		},
		{
			name:         "rerank query and documents",
			endpointType: endpointTypeRerank,
			body:         `{"model":"rerank-1","query":"abc","documents":["de","fgh"]}`,
			want:         8,
		},
		{
			name:         "decisions state and questions, assets left out",
			endpointType: endpointTypeDecisions,
			body:         `{"model":"vela3-lite","state":"abc","questions":{"q":1},"assets":{"img":"AAAAAAAAAAAAAAAA"}}`,
			want:         12,
		},
		{
			name:         "decisions batch sizes every entry's state and questions",
			endpointType: endpointTypeDecisions,
			body:         `{"model":"vela3-lite","states":{"a":{"state":"abc","questions":{"q":1}},"b":{"state":"de","questions":{"q":2},"images":["AAAAAAAA"]}},"assets":{"img":"AAAAAAAAAAAAAAAA"}}`,
			want:         23,
		},
		{
			name:         "unparseable decisions body sizes as zero",
			endpointType: endpointTypeDecisions,
			body:         `not json`,
			want:         0,
		},
		{
			name:         "image prompt",
			endpointType: endpointTypeImage,
			body:         `{"model":"dall-e-3","prompt":"a red cube"}`,
			want:         10,
		},
		{
			name:         "tts input",
			endpointType: endpointTypeTTS,
			body:         `{"model":"tts-1","input":"say this","voice":"alloy"}`,
			want:         8,
		},
		{
			name:         "music caption and lyrics",
			endpointType: endpointTypeMusic,
			body:         `{"model":"koboldcpp/music","caption":"synth pop","lyrics":"la la","duration":10}`,
			want:         14,
		},
		{
			name:         "multipart family is not guessed at",
			endpointType: endpointTypeSTT,
			body:         `{"model":"whisper-1"}`,
			want:         0,
		},
		{
			name:         "unparseable body sizes as zero",
			endpointType: endpointTypeEmbeddings,
			body:         `not json`,
			want:         0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := passthroughPromptTextBytes([]byte(tc.body), tc.endpointType); got != tc.want {
				t.Errorf("passthroughPromptTextBytes = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestPassthroughPromptTextBytes_IgnoresBlobs keeps the sizer from doing the one
// thing that would be worse than undercharging. A base64 image or an audio blob
// is orders of magnitude larger than the tokens it costs, so sizing it by bytes
// would invent an enormous charge. promptTextBytes already refuses to measure
// image_url and input_audio parts for the same reason.
func TestPassthroughPromptTextBytes_IgnoresBlobs(t *testing.T) {
	blob := strings.Repeat("A", 4096) // stands in for a base64 image payload
	body := `{"model":"dall-e-3","prompt":"tiny","image":"` + blob + `"}`
	got := passthroughPromptTextBytes([]byte(body), endpointTypeImage)
	if got != len("tiny") {
		t.Errorf("sized = %d, want %d: only the prompt text may be measured", got, len("tiny"))
	}
}

// TestEstimateTokens_UsesTheDocumentedRatio pins the conversion the sizer feeds,
// so the pre-tokenised branch above stays in the same unit as the text branches.
func TestEstimateTokens_UsesTheDocumentedRatio(t *testing.T) {
	if got := estimateTokens(bytesPerToken * 3); got != 3 {
		t.Errorf("estimateTokens(%d) = %d, want 3", bytesPerToken*3, got)
	}
	if got := estimateTokens(1); got != 1 {
		t.Errorf("estimateTokens(1) = %d, want 1 (any delivered text costs at least one token)", got)
	}
	if got := estimateTokens(0); got != 0 {
		t.Errorf("estimateTokens(0) = %d, want 0", got)
	}
}

// TestPassthrough_OversizedJSONChargesTheEstimate is the end-to-end half: the
// oversized branch forwards a complete provider response, and must charge the
// caller's quota for it rather than nothing. The prompt size is derived from a
// real embeddings body through the same sizer serveJSONPassthrough uses, so the
// test cannot pass on a value production would never produce.
//
// The request LOG stays at zero on purpose. Usage was never extracted here, so
// nothing was measured, and the log reports measured usage only — the estimate
// charges the quota without being reported as a provider figure, exactly as the
// chat and streaming paths do it.
func TestPassthrough_OversizedJSONChargesTheEstimate(t *testing.T) {
	h := newIntegrationHandler()
	t.Cleanup(func() { stopUnitHandler(h) })
	vkRepo := &mockVirtualKeyRepo{}
	h.virtualKeyRepo = vkRepo

	reqBody := `{"model":"text-embedding-3","input":"` + strings.Repeat("d", 400) + `"}`
	logData := &requestLogData{
		id:              uuid.New().String(),
		modelID:         "text-embedding-x",
		endpointType:    endpointTypeEmbeddings,
		virtualKeyName:  "test-key",
		virtualKeyID:    "00000000-0000-0000-0000-000000000001",
		state:           "streaming",
		promptTextBytes: passthroughPromptTextBytes([]byte(reqBody), endpointTypeEmbeddings),
	}
	if logData.promptTextBytes != 400 {
		t.Fatalf("sizer produced %d bytes for the probe body, want 400", logData.promptTextBytes)
	}
	st := &requestState{startTime: time.Now(), logData: logData, vkHash: "test-hash"}
	h.insertRequestLogAsync(logData)
	time.Sleep(20 * time.Millisecond)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"data":"` + strings.Repeat("a", passthroughJSONBufferCap) + `"}`)),
	}
	rec := httptest.NewRecorder()
	h.serveBufferedJSONPassthrough(rec, httptest.NewRequest("POST", "/v1/embeddings", http.NoBody), st, modelCandidate{
		model:    &model.Model{ID: uuid.New(), ModelID: "text-embedding-x"},
		provider: &provider.Provider{ID: uuid.New(), Name: "test-provider"},
	}, resp, "application/json", 1, 10.0, false)

	const wantCharge = 100 // 400 prompt bytes at the conventional 4 bytes per token
	if got := singleAddTokens(t, vkRepo); got != wantCharge {
		t.Errorf("charged %d tokens against the key, want %d", got, wantCharge)
	}
	if logData.tokensPrompt != 0 || logData.tokensCompletion != 0 {
		t.Errorf("request log usage = (%d,%d), want (0,0): an estimate is not measured usage",
			logData.tokensPrompt, logData.tokensCompletion)
	}
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
}

// TestPassthrough_OversizedJSONCutShortIsFailed: an oversized answer whose
// remainder stops with a read error (the upstream reset mid-body) reached the
// client as truncated JSON. The row must say failed with the copy error, not
// completed, and the quota is still charged for what the provider produced.
func TestPassthrough_OversizedJSONCutShortIsFailed(t *testing.T) {
	h := newIntegrationHandler()
	t.Cleanup(func() { stopUnitHandler(h) })
	vkRepo := &mockVirtualKeyRepo{}
	h.virtualKeyRepo = vkRepo

	reqBody := `{"model":"text-embedding-3","input":"` + strings.Repeat("d", 400) + `"}`
	logData := &requestLogData{
		id:              uuid.New().String(),
		modelID:         "text-embedding-x",
		endpointType:    endpointTypeEmbeddings,
		virtualKeyName:  "test-key",
		virtualKeyID:    "00000000-0000-0000-0000-000000000001",
		state:           "streaming",
		promptTextBytes: passthroughPromptTextBytes([]byte(reqBody), endpointTypeEmbeddings),
	}
	st := &requestState{startTime: time.Now(), logData: logData, vkHash: "test-hash"}
	h.insertRequestLogAsync(logData)
	time.Sleep(20 * time.Millisecond)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(io.MultiReader(
			strings.NewReader(`{"data":"`+strings.Repeat("a", passthroughJSONBufferCap+64)),
			iotest{}, // the upstream's read fails partway through the remainder
		)),
	}
	rec := httptest.NewRecorder()
	h.serveBufferedJSONPassthrough(rec, httptest.NewRequest("POST", "/v1/embeddings", http.NoBody), st, modelCandidate{
		model:    &model.Model{ID: uuid.New(), ModelID: "text-embedding-x"},
		provider: &provider.Provider{ID: uuid.New(), Name: "test-provider"},
	}, resp, "application/json", 1, 10.0, false)

	if logData.state != "failed" {
		t.Errorf("state = %q, want failed for a body cut short", logData.state)
	}
	if !strings.Contains(logData.errorMessage, "response copy error") {
		t.Errorf("error message = %q, want the copy error recorded", logData.errorMessage)
	}
	// Status 0 and a kind, as a failed chat stream is recorded: the stats count
	// a row as an error by its status, and the upstream's 200 would hide it.
	if logData.statusCode != 0 || logData.errorKind != KindProviderError {
		t.Errorf("status = %d kind = %q, want 0 and %q", logData.statusCode, logData.errorKind, KindProviderError)
	}
	if got := singleAddTokens(t, vkRepo); got != 100 {
		t.Errorf("charged %d tokens against the key, want 100: the provider still billed it", got)
	}
}

// TestPassthrough_NoUsageBlockStillMeters is the sibling of the oversized case,
// and the half the first fix left behind. A normal-sized pass-through response
// that carries no "usage" block extracts (0,0), and the guard below it only
// charged when one of them was non-zero, so nothing was metered at all.
//
// Image generation returns JSON and routinely reports no usage, so it is the
// family this branch actually rescues. Text-to-speech does NOT reach here: it
// answers audio/mpeg and routes to serveStreamedPassthrough, which is covered
// by TestStreamedPassthrough_BinaryResponseIsMetered. Labelling this case as
// TTS, as an earlier version did, described a JSON response TTS never returns.
func TestPassthrough_NoUsageBlockStillMeters(t *testing.T) {
	h := newIntegrationHandler()
	t.Cleanup(func() { stopUnitHandler(h) })
	vkRepo := &mockVirtualKeyRepo{}
	h.virtualKeyRepo = vkRepo

	reqBody := `{"model":"dall-e-3","prompt":"` + strings.Repeat("s", 400) + `"}`
	logData := &requestLogData{
		id:              uuid.New().String(),
		modelID:         "dall-e-3",
		endpointType:    endpointTypeImage,
		virtualKeyName:  "test-key",
		virtualKeyID:    "00000000-0000-0000-0000-000000000001",
		state:           "streaming",
		promptTextBytes: passthroughPromptTextBytes([]byte(reqBody), endpointTypeImage),
	}
	if logData.promptTextBytes != 400 {
		t.Fatalf("probe body sized %d, want 400", logData.promptTextBytes)
	}
	st := &requestState{startTime: time.Now(), logData: logData, vkHash: "test-hash"}
	h.insertRequestLogAsync(logData)
	time.Sleep(20 * time.Millisecond)

	// A perfectly ordinary provider response with no usage block, under the
	// key providers actually use for the image.
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"created":1,"data":[{"b64_json":"AAAA"}]}`)),
	}
	h.serveBufferedJSONPassthrough(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/images/generations", http.NoBody), st, modelCandidate{
		model:    &model.Model{ID: uuid.New(), ModelID: "dall-e-3"},
		provider: &provider.Provider{ID: uuid.New(), Name: "test-provider"},
	}, resp, "application/json", 1, 10.0, false)

	const wantCharge = 100 // 400 prompt bytes at 4 bytes per token
	if got := singleAddTokens(t, vkRepo); got != wantCharge {
		t.Errorf("charged %d tokens, want %d: a response without usage must still meter", got, wantCharge)
	}
	if logData.tokensPrompt != 0 {
		t.Errorf("request log prompt = %d, want 0: an estimate is not measured usage", logData.tokensPrompt)
	}
}

// TestPassthrough_ReportedUsageWinsOverEstimate keeps the estimate from
// displacing a real figure: when the provider does report usage, that is what
// gets charged and what the request log records.
func TestPassthrough_ReportedUsageWinsOverEstimate(t *testing.T) {
	h := newIntegrationHandler()
	t.Cleanup(func() { stopUnitHandler(h) })
	vkRepo := &mockVirtualKeyRepo{}
	h.virtualKeyRepo = vkRepo

	logData := &requestLogData{
		id:              uuid.New().String(),
		modelID:         "text-embedding-x",
		endpointType:    endpointTypeEmbeddings,
		virtualKeyName:  "test-key",
		virtualKeyID:    "00000000-0000-0000-0000-000000000001",
		state:           "streaming",
		promptTextBytes: 4000, // an estimate here would be 1000 tokens
	}
	st := &requestState{startTime: time.Now(), logData: logData, vkHash: "test-hash"}
	h.insertRequestLogAsync(logData)
	time.Sleep(20 * time.Millisecond)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"usage":{"prompt_tokens":7,"total_tokens":7}}`)),
	}
	h.serveBufferedJSONPassthrough(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/embeddings", http.NoBody), st, modelCandidate{
		model:    &model.Model{ID: uuid.New(), ModelID: "text-embedding-x"},
		provider: &provider.Provider{ID: uuid.New(), Name: "test-provider"},
	}, resp, "application/json", 1, 10.0, false)

	if got := singleAddTokens(t, vkRepo); got != 7 {
		t.Errorf("charged %d, want the provider's reported 7", got)
	}
	if logData.tokensPrompt != 7 {
		t.Errorf("request log prompt = %d, want the measured 7", logData.tokensPrompt)
	}
}

// TestPassthrough_OversizedJSONClientLeftMidCopyIs499: the same cut-short
// remainder, but the caller hung up: the row is the 499 client_disconnect a
// caller leaving before the first byte is stored as, not a provider failure.
func TestPassthrough_OversizedJSONClientLeftMidCopyIs499(t *testing.T) {
	h := newIntegrationHandler()
	t.Cleanup(func() { stopUnitHandler(h) })
	st := passthroughState(uuid.New())
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(io.MultiReader(
			strings.NewReader(`{"data":"`+strings.Repeat("a", passthroughJSONBufferCap+64)),
			&errorReader{err: context.Canceled},
		)),
	}
	req := httptest.NewRequest("POST", "/v1/embeddings", http.NoBody).WithContext(cancelledContext())
	h.serveBufferedJSONPassthrough(httptest.NewRecorder(), req, st, modelCandidate{
		model:    &model.Model{ID: uuid.New(), ModelID: "text-embedding-3-small"},
		provider: &provider.Provider{ID: st.logData.providerID, Name: "p"},
	}, resp, "application/json", 1, 5, false)
	if st.logData.state != "failed" || st.logData.statusCode != statusClientClosedRequest || st.logData.errorKind != KindClientDisconnect {
		t.Errorf("row = %s %d %q, want failed 499 client_disconnect", st.logData.state, st.logData.statusCode, st.logData.errorKind)
	}
}

// firstReadBody hands its whole payload back from the first Read together with
// err, the shape a body cut right after its first bytes produces.
type firstReadBody struct {
	data string
	err  error
	done bool
}

func (b *firstReadBody) Read(p []byte) (int, error) {
	if b.done {
		return 0, b.err
	}
	b.done = true
	return copy(p, b.data), b.err
}

// TestStreamedPassthrough_FirstReadWithAFailureIsFailed: a streamed pass-through
// whose first Read returns its bytes together with a read failure was copied out
// and recorded as completed with the upstream's 200. It is failed now, with the
// row status and kind the stats count as an error; the same bytes with io.EOF
// are a complete answer.
func TestStreamedPassthrough_FirstReadWithAFailureIsFailed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		wantState string
		wantCode  int
		wantKind  ErrorKind
	}{
		{"cut after the first bytes", io.ErrUnexpectedEOF, "failed", 0, KindProviderError},
		{"whole body in one read", io.EOF, "completed", http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newIntegrationHandler()
			t.Cleanup(func() { stopUnitHandler(h) })
			st := passthroughState(uuid.New())
			st.logData.endpointType = endpointTypeTTS
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"audio/mpeg"}},
				Body:       io.NopCloser(&firstReadBody{data: "ID3\x04 partial mp3", err: tc.err}),
			}
			h.serveStreamedPassthrough(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/audio/speech", http.NoBody), st,
				modelCandidate{model: &model.Model{ID: uuid.New(), ModelID: "tts-1"}, provider: &provider.Provider{ID: st.logData.providerID, Name: "p"}},
				resp, "audio/mpeg", false, 1, 5, false)
			if st.logData.state != tc.wantState || st.logData.statusCode != tc.wantCode || st.logData.errorKind != tc.wantKind {
				t.Errorf("row = %s %d %q, want %s %d %q", st.logData.state, st.logData.statusCode, st.logData.errorKind,
					tc.wantState, tc.wantCode, tc.wantKind)
			}
		})
	}
}

// TestStreamedPassthrough_BinaryResponseIsMetered covers where text-to-speech
// actually lands. /v1/audio/speech answers audio/mpeg, which is neither JSON nor
// SSE, so it routes to serveStreamedPassthrough — and there the SSE tail that
// carries usage is only allocated for SSE, so the usage report is structurally
// always absent for audio. Guarding the debit on a report that can never arrive
// left TTS unmetered on every single request.
//
// A previous version of this fix claimed to have rescued TTS while only touching
// the JSON branch, and its test constructed a JSON response TTS never returns.
func TestStreamedPassthrough_BinaryResponseIsMetered(t *testing.T) {
	h := newIntegrationHandler()
	t.Cleanup(func() { stopUnitHandler(h) })
	vkRepo := &mockVirtualKeyRepo{}
	h.virtualKeyRepo = vkRepo

	reqBody := `{"model":"tts-1","input":"` + strings.Repeat("s", 400) + `","voice":"alloy"}`
	logData := &requestLogData{
		id:              uuid.New().String(),
		modelID:         "tts-1",
		endpointType:    endpointTypeTTS,
		virtualKeyName:  "test-key",
		virtualKeyID:    "00000000-0000-0000-0000-000000000001",
		state:           "streaming",
		promptTextBytes: passthroughPromptTextBytes([]byte(reqBody), endpointTypeTTS),
	}
	if logData.promptTextBytes != 400 {
		t.Fatalf("probe body sized %d, want 400", logData.promptTextBytes)
	}
	st := &requestState{startTime: time.Now(), logData: logData, vkHash: "test-hash"}
	h.insertRequestLogAsync(logData)
	time.Sleep(20 * time.Millisecond)

	// Real shape: binary audio, no usage anywhere.
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"audio/mpeg"}},
		Body:       io.NopCloser(strings.NewReader("ID3\x04\x00\x00\x00fake mp3 payload")),
	}
	req := httptest.NewRequest("POST", "/v1/audio/speech", http.NoBody)
	h.serveStreamedPassthrough(httptest.NewRecorder(), req, st, modelCandidate{
		model:    &model.Model{ID: uuid.New(), ModelID: "tts-1"},
		provider: &provider.Provider{ID: uuid.New(), Name: "test-provider"},
	}, resp, "audio/mpeg", false, 1, 10.0, false)

	const wantCharge = 100 // 400 prompt bytes at 4 bytes per token
	if got := singleAddTokens(t, vkRepo); got != wantCharge {
		t.Errorf("charged %d tokens for a TTS request, want %d: binary passthrough must meter too", got, wantCharge)
	}
}

// TestPassthrough_EmptyAnswerIsNotCharged is the gate on the estimate. An
// aggregator in front of a retired model answers 200 with `{"data":[]}` — the
// case passthroughAnswered exists to detect — and that costs the operator
// nothing, so charging a full prompt estimate for it would bill the caller for
// every empty reply. estimateMissingUsage states the same rule for streams:
// nothing is estimated when nothing was delivered.
func TestPassthrough_EmptyAnswerIsNotCharged(t *testing.T) {
	h := newIntegrationHandler()
	t.Cleanup(func() { stopUnitHandler(h) })
	vkRepo := &mockVirtualKeyRepo{}
	h.virtualKeyRepo = vkRepo

	logData := &requestLogData{
		id:              uuid.New().String(),
		modelID:         "text-embedding-x",
		endpointType:    endpointTypeEmbeddings,
		virtualKeyName:  "test-key",
		virtualKeyID:    "00000000-0000-0000-0000-000000000001",
		state:           "streaming",
		promptTextBytes: 4000,
	}
	st := &requestState{startTime: time.Now(), logData: logData, vkHash: "test-hash"}
	h.insertRequestLogAsync(logData)
	time.Sleep(20 * time.Millisecond)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"data":[]}`)),
	}
	h.serveBufferedJSONPassthrough(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/embeddings", http.NoBody), st, modelCandidate{
		model:    &model.Model{ID: uuid.New(), ModelID: "text-embedding-x"},
		provider: &provider.Provider{ID: uuid.New(), Name: "test-provider"},
	}, resp, "application/json", 1, 10.0, false)

	if len(vkRepo.addTokensCalls) != 0 {
		t.Errorf("charged %d times for an empty answer, want 0", len(vkRepo.addTokensCalls))
	}
}

// TestMultipartPromptTextBytes_SizesFormFieldsNotTheUpload keeps the multipart
// families from being the next silent no-op: their prompt is a form field, and
// leaving promptTextBytes at zero would make every estimate downstream charge
// nothing, exactly as the chat-only sizer did for the JSON families.
func TestMultipartPromptTextBytes_SizesFormFieldsNotTheUpload(t *testing.T) {
	parts := []multipartPart{
		{fieldName: "model", data: []byte("whisper-1")},                       // routing
		{fieldName: "language", data: []byte("en")},                           // config
		{fieldName: "response_format", data: []byte("verbose_json")},          // config
		{fieldName: "temperature", data: []byte("0")},                         // config
		{fieldName: "prompt", data: []byte("transcribe carefully")},           // 20 bytes, the only prompt
		{fieldName: "file", fileName: "audio.mp3", data: make([]byte, 5<<20)}, // the upload
	}
	if got, want := multipartPromptTextBytes(parts), 20; got != want {
		t.Errorf("sized %d, want %d: only the prompt field counts", got, want)
	}
}

// TestMultipartPromptTextBytes_MetadataOnlyFormSizesNothing is the overcharge
// guard. Every field on these forms except "prompt" is configuration, so a
// request that sends only options and a file must size to zero PROMPT BYTES: an
// allowlist keeps a newly added provider parameter from silently becoming
// billable text.
//
// Zero bytes is not zero charge. This is the exact shape that made a served
// transcription free, so the charge path applies minPassthroughTokens on top —
// see TestMultipartPassthrough_NoPromptFieldStillMeters. The two are separate
// on purpose: the sizer says what text the caller sent, the charge decides what
// a delivered request costs.
func TestMultipartPromptTextBytes_MetadataOnlyFormSizesNothing(t *testing.T) {
	parts := []multipartPart{
		{fieldName: "model", data: []byte("whisper-1")},
		{fieldName: "language", data: []byte("en")},
		{fieldName: "response_format", data: []byte("verbose_json")},
		{fieldName: "temperature", data: []byte("0")},
		{fieldName: "timestamp_granularities[]", data: []byte("word")},
		{fieldName: "size", data: []byte("1024x1024")},
		{fieldName: "n", data: []byte("1")},
		{fieldName: "file", fileName: "audio.mp3", data: make([]byte, 1<<20)},
	}
	if got := multipartPromptTextBytes(parts); got != 0 {
		t.Errorf("sized %d, want 0: configuration fields are not prompt text and must not be charged", got)
	}
}

// TestMultipartPassthrough_NoPromptFieldStillMeters closes the free-request
// hole the allowlist above left behind.
//
// multipartPromptTextBytes counts only the "prompt" form field, correctly: every
// other field is configuration and charging for it bills the caller for their
// own options. But "prompt" is OPTIONAL on transcriptions and translations, and
// /images/variations has no such field at all, so the ordinary shape of these
// requests sizes as zero. The estimate then came out zero, nothing was debited,
// and a served transcription cost the key nothing at all — no tokens_used, no
// TPM draw — on every request.
//
// A served pass-through request is never free. The upload still is not measured
// (see multipartPromptTextBytes: it is the payload, not the prompt, and sizing
// it would invent an enormous charge), so what is charged is a floor, not a
// proportional estimate.
func TestMultipartPassthrough_NoPromptFieldStillMeters(t *testing.T) {
	h := newIntegrationHandler()
	t.Cleanup(func() { stopUnitHandler(h) })
	vkRepo := &mockVirtualKeyRepo{}
	h.virtualKeyRepo = vkRepo

	// Exactly what ingestMultipartRequest produces for a transcription that
	// sends only a file and its options: no prompt field, so zero prompt bytes.
	parts := []multipartPart{
		{fieldName: "model", data: []byte("whisper-1")},
		{fieldName: "response_format", data: []byte("json")},
		{fieldName: "file", fileName: "audio.mp3", data: make([]byte, 3<<20)},
	}
	logData := &requestLogData{
		id:              uuid.New().String(),
		modelID:         "whisper-1",
		endpointType:    endpointTypeSTT,
		virtualKeyName:  "test-key",
		virtualKeyID:    "00000000-0000-0000-0000-000000000001",
		state:           "streaming",
		promptTextBytes: multipartPromptTextBytes(parts),
	}
	if logData.promptTextBytes != 0 {
		t.Fatalf("probe sized %d prompt bytes, want 0 (the case under test)", logData.promptTextBytes)
	}
	st := &requestState{startTime: time.Now(), logData: logData, vkHash: "test-hash"}
	h.insertRequestLogAsync(logData)
	time.Sleep(20 * time.Millisecond)

	// A real transcription answer, with no usage block (the common case).
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"text":"hello there"}`)),
	}
	h.serveBufferedJSONPassthrough(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/embeddings", http.NoBody), st, modelCandidate{
		model:    &model.Model{ID: uuid.New(), ModelID: "whisper-1"},
		provider: &provider.Provider{ID: uuid.New(), Name: "test-provider"},
	}, resp, "application/json", 1, 10.0, false)

	got := singleAddTokens(t, vkRepo)
	if got == 0 {
		t.Fatal("charged 0 tokens: a served transcription with no prompt field is free, evading tokens_used and the TPM budget")
	}
	// Literal, not minPassthroughTokens: comparing the charge against the same
	// constant the code uses would pass for any value of it, including one large
	// enough to overcharge every zero-prompt request. The floor is a
	// billing-visible number, so changing it should break a test.
	if got != 1 {
		t.Errorf("charged %d tokens, want 1 (minPassthroughTokens)", got)
	}
	if logData.tokensPrompt != 0 {
		t.Errorf("request log prompt = %d, want 0: a floor is not measured usage", logData.tokensPrompt)
	}
	// The floor does price the row, though: the charge ran before the terminal
	// write, so a budget sees what the provider billed and did not count.
	if logData.estimatedPrompt != 1 {
		t.Errorf("estimatedPrompt = %d, want 1: the floor must reach the row's price", logData.estimatedPrompt)
	}
}

// TestMultipartPassthrough_FloorDoesNotDisplaceRealFigures keeps the floor from
// becoming a ceiling or a substitute: a request that does carry prompt text is
// charged its estimate, and a provider that reports usage is charged that.
func TestMultipartPassthrough_FloorDoesNotDisplaceRealFigures(t *testing.T) {
	newLog := func(promptBytes int) *requestLogData {
		return &requestLogData{
			id:              uuid.New().String(),
			modelID:         "whisper-1",
			endpointType:    endpointTypeSTT,
			virtualKeyName:  "test-key",
			virtualKeyID:    "00000000-0000-0000-0000-000000000001",
			state:           "streaming",
			promptTextBytes: promptBytes,
		}
	}

	t.Run("a sized prompt is charged its estimate, not the floor", func(t *testing.T) {
		h := newIntegrationHandler()
		t.Cleanup(func() { stopUnitHandler(h) })
		vkRepo := &mockVirtualKeyRepo{}
		h.virtualKeyRepo = vkRepo

		logData := newLog(400) // 100 tokens, far above the floor
		st := &requestState{startTime: time.Now(), logData: logData, vkHash: "test-hash"}
		h.insertRequestLogAsync(logData)
		time.Sleep(20 * time.Millisecond)

		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"text":"ok"}`)),
		}
		h.serveBufferedJSONPassthrough(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/embeddings", http.NoBody), st, modelCandidate{
			model:    &model.Model{ID: uuid.New(), ModelID: "whisper-1"},
			provider: &provider.Provider{ID: uuid.New(), Name: "test-provider"},
		}, resp, "application/json", 1, 10.0, false)

		if got := singleAddTokens(t, vkRepo); got != 100 {
			t.Errorf("charged %d, want 100: the floor must not replace a real estimate", got)
		}
	})

	t.Run("reported usage wins over the floor", func(t *testing.T) {
		h := newIntegrationHandler()
		t.Cleanup(func() { stopUnitHandler(h) })
		vkRepo := &mockVirtualKeyRepo{}
		h.virtualKeyRepo = vkRepo

		logData := newLog(0)
		st := &requestState{startTime: time.Now(), logData: logData, vkHash: "test-hash"}
		h.insertRequestLogAsync(logData)
		time.Sleep(20 * time.Millisecond)

		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(
				`{"text":"ok","usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`)),
		}
		h.serveBufferedJSONPassthrough(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/embeddings", http.NoBody), st, modelCandidate{
			model:    &model.Model{ID: uuid.New(), ModelID: "whisper-1"},
			provider: &provider.Provider{ID: uuid.New(), Name: "test-provider"},
		}, resp, "application/json", 1, 10.0, false)

		if got := singleAddTokens(t, vkRepo); got != 10 {
			t.Errorf("charged %d, want 10: a reported figure always wins", got)
		}
	})
}

// TestPassthroughFloor_StaysBehindTheDeliveryGate keeps the floor from undoing
// the gate it sits behind. An aggregator in front of a retired model answering
// 200 with `{"data":[]}` served nothing, and charging even one token there would
// bill the caller on every empty answer — the regression the gate was added to
// prevent.
//
// passthroughAnswered inspects the body for every JSON family but audio, so
// rerank and image generation are behind the same gate. For the audio families
// any non-empty 200 body counts as delivered, so a junk answer there does draw
// the floor. That is the intended trade — one token is the price of not being
// able to tell a bad transcription from a good one, and per-key RPS limiting
// bounds how often it can be paid.
func TestPassthroughFloor_StaysBehindTheDeliveryGate(t *testing.T) {
	for _, tc := range []struct {
		endpoint, path, body string
	}{
		{endpointTypeEmbeddings, "/v1/embeddings", `{"data":[]}`},
		{endpointTypeRerank, "/v1/rerank", `{"results":[]}`},
		{endpointTypeDecisions, "/v1/systemone", `{"model":"m","answers":{}}`},
		{endpointTypeImage, "/v1/images/generations", `{"created":1,"data":[]}`},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			h := newIntegrationHandler()
			t.Cleanup(func() { stopUnitHandler(h) })
			vkRepo := &mockVirtualKeyRepo{}
			h.virtualKeyRepo = vkRepo

			logData := &requestLogData{
				id:              uuid.New().String(),
				modelID:         "m",
				endpointType:    tc.endpoint,
				virtualKeyName:  "test-key",
				virtualKeyID:    "00000000-0000-0000-0000-000000000001",
				state:           "streaming",
				promptTextBytes: 0,
			}
			st := &requestState{startTime: time.Now(), logData: logData, vkHash: "test-hash"}
			h.insertRequestLogAsync(logData)
			time.Sleep(20 * time.Millisecond)

			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}
			h.serveBufferedJSONPassthrough(httptest.NewRecorder(), httptest.NewRequest("POST", tc.path, http.NoBody), st, modelCandidate{
				model:    &model.Model{ID: uuid.New(), ModelID: "m"},
				provider: &provider.Provider{ID: uuid.New(), Name: "test-provider"},
			}, resp, "application/json", 1, 10.0, false)

			if n := len(vkRepo.addTokensCalls); n != 0 {
				t.Errorf("charged %d times for an empty answer, want 0: the floor must not defeat the delivery gate", n)
			}
		})
	}
}

// TestOversizedPassthrough_ZeroPromptStillMeters covers the sibling branch the
// first attempt at the floor missed.
//
// serveBufferedJSONPassthrough charges in two places: the ordinary path, and an
// oversized path that streams past the 8 MiB cap with usage extraction skipped.
// The oversized one hand-rolled its own estimate behind the identical
// `if estimated > 0` guard, so the zero-prompt families were still free there
// after the floor was added below it. /images/variations has no prompt field at
// all and four b64_json images clear the cap routinely, so the endpoint that
// motivated the fix stayed free on exactly the requests that cost the most.
func TestOversizedPassthrough_ZeroPromptStillMeters(t *testing.T) {
	h := newIntegrationHandler()
	t.Cleanup(func() { stopUnitHandler(h) })
	vkRepo := &mockVirtualKeyRepo{}
	h.virtualKeyRepo = vkRepo

	logData := &requestLogData{
		id:              uuid.New().String(),
		modelID:         "dall-e-2",
		endpointType:    endpointTypeImage,
		virtualKeyName:  "test-key",
		virtualKeyID:    "00000000-0000-0000-0000-000000000001",
		state:           "streaming",
		promptTextBytes: 0, // /images/variations carries no prompt field
	}
	st := &requestState{startTime: time.Now(), logData: logData, vkHash: "test-hash"}
	h.insertRequestLogAsync(logData)
	time.Sleep(20 * time.Millisecond)

	// A body past passthroughJSONBufferCap, as four b64_json images produce.
	huge := `{"created":1,"data":[{"b64_json":"` + strings.Repeat("A", passthroughJSONBufferCap+16) + `"}]}`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(huge)),
	}
	h.serveBufferedJSONPassthrough(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/images/generations", http.NoBody), st, modelCandidate{
		model:    &model.Model{ID: uuid.New(), ModelID: "dall-e-2"},
		provider: &provider.Provider{ID: uuid.New(), Name: "test-provider"},
	}, resp, "application/json", 1, 10.0, false)

	got := singleAddTokens(t, vkRepo)
	if got == 0 {
		t.Fatal("charged 0 tokens: an oversized answer with no prompt text is free, on the costliest requests")
	}
	if got != 1 {
		t.Errorf("charged %d tokens, want 1 (minPassthroughTokens)", got)
	}
}

// TestStreamedPassthrough_ZeroPromptStillMeters pins the floor on the OTHER
// serve path. A transcription with response_format=text|srt|vtt answers
// text/plain, which is neither JSON nor SSE, so it routes to
// serveStreamedPassthrough — a branch none of the other floor tests touch.
// Without this, a refactor that inlined the floor into the buffered branch
// would keep the suite green while re-freeing every non-JSON transcription.
func TestStreamedPassthrough_ZeroPromptStillMeters(t *testing.T) {
	h := newIntegrationHandler()
	t.Cleanup(func() { stopUnitHandler(h) })
	vkRepo := &mockVirtualKeyRepo{}
	h.virtualKeyRepo = vkRepo

	logData := &requestLogData{
		id:              uuid.New().String(),
		modelID:         "whisper-1",
		endpointType:    endpointTypeSTT,
		virtualKeyName:  "test-key",
		virtualKeyID:    "00000000-0000-0000-0000-000000000001",
		state:           "streaming",
		promptTextBytes: 0,
	}
	st := &requestState{startTime: time.Now(), logData: logData, vkHash: "test-hash"}
	h.insertRequestLogAsync(logData)
	time.Sleep(20 * time.Millisecond)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/plain"}},
		Body:       io.NopCloser(strings.NewReader("hello there, this is the transcript")),
	}
	h.serveStreamedPassthrough(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", http.NoBody),
		st, modelCandidate{
			model:    &model.Model{ID: uuid.New(), ModelID: "whisper-1"},
			provider: &provider.Provider{ID: uuid.New(), Name: "test-provider"},
		}, resp, "text/plain", false, 1, 10.0, false)

	got := singleAddTokens(t, vkRepo)
	if got == 0 {
		t.Fatal("charged 0 tokens: a response_format=text transcription answers text/plain and is free on the streamed path")
	}
	if got != 1 {
		t.Errorf("charged %d tokens, want 1 (minPassthroughTokens)", got)
	}
}

// TestPassthrough_RerankSearchUnitsPriceTheRow: Cohere bills a rerank in
// search units (meta.billed_units.search_units), not tokens. The buffered
// pass-through reads the units off the answer, the terminal write stores them
// and prices the row at the served model's per-thousand search price, so a
// budget sees the rerank spend. The token limits are still charged the prompt
// estimate, as for every pass-through family without a usage block.
func TestPassthrough_RerankSearchUnitsPriceTheRow(t *testing.T) {
	h := newIntegrationHandler()
	t.Cleanup(func() { stopUnitHandler(h) })
	vkRepo := &mockVirtualKeyRepo{}
	h.virtualKeyRepo = vkRepo

	reqBody := `{"model":"rerank-v4.0-pro","query":"capybara","documents":["a giant rodent","the capital of France"],"top_n":1}`
	logData := &requestLogData{
		id:              uuid.New().String(),
		modelID:         "rerank-v4.0-pro",
		endpointType:    endpointTypeRerank,
		virtualKeyName:  "test-key",
		virtualKeyID:    "00000000-0000-0000-0000-000000000001",
		state:           "streaming",
		promptTextBytes: passthroughPromptTextBytes([]byte(reqBody), endpointTypeRerank),
	}
	st := &requestState{startTime: time.Now(), logData: logData, vkHash: "test-hash"}
	h.insertRequestLogAsync(logData)
	h.WaitForInsert(logData)
	t.Cleanup(func() {
		_, _ = h.dbPool.Exec(context.Background(), `DELETE FROM request_logs WHERE id = $1`, logData.id)
	})

	price := 2.5
	served := &model.Model{ID: uuid.New(), ModelID: "rerank-v4.0-pro", SearchPricePerThousand: &price}
	// The attempt path stamps the serving model before the answer is read.
	logData.servedModel = served
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"results":[{"index":0,"relevance_score":0.9}],"meta":{"api_version":{"version":"2"},"billed_units":{"search_units":3}}}`)),
	}
	h.serveBufferedJSONPassthrough(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/rerank", http.NoBody), st, modelCandidate{
		model:    served,
		provider: &provider.Provider{ID: uuid.New(), Name: "cohere"},
	}, resp, "application/json", 1, 10.0, false)

	if logData.searchUnits != 3 {
		t.Fatalf("searchUnits = %d, want 3 read off meta.billed_units", logData.searchUnits)
	}
	if got := singleAddTokens(t, vkRepo); got == 0 {
		t.Errorf("charged %d tokens, want the prompt estimate against the token limits", got)
	}
	var units int
	var cost *float64
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := h.dbPool.QueryRow(context.Background(), `SELECT search_units, cost_usd FROM request_logs WHERE id = $1`, logData.id).Scan(&units, &cost); err != nil {
			t.Fatalf("read row: %v", err)
		}
		if cost != nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if units != 3 {
		t.Errorf("stored search_units = %d, want 3", units)
	}
	if cost == nil || *cost < 0.0075-1e-12 || *cost > 0.0075+1e-12 {
		t.Errorf("cost_usd = %v, want 0.0075 (3 units at $2.50 per thousand)", cost)
	}
}
