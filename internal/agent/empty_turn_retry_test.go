package agent

import (
	"context"
	"testing"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/stretchr/testify/require"
)

// silentToolStepModel streams a reasoning-only step that ends with finish
// "stop" on its first call — the shape a thinking-default server leaks a
// tool call into — and a text answer on every later call. With
// silentFirst unset it streams text on every call instead.
type silentToolStepModel struct {
	fakeLanguageModel
	silentFirst bool
	calls       int
	seen        []fantasy.Call
}

func (m *silentToolStepModel) Stream(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	m.calls++
	m.seen = append(m.seen, call)
	silent := m.silentFirst && m.calls == 1
	return func(yield func(fantasy.StreamPart) bool) {
		if silent {
			_ = yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeReasoningDelta, ID: "r", Delta: "planning"}) &&
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
			return
		}
		_ = yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "t"}) &&
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "t", Delta: "done"}) &&
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextEnd, ID: "t"}) &&
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
	}, nil
}

func collectStreamParts(t *testing.T, model fantasy.LanguageModel, call fantasy.Call) []fantasy.StreamPart {
	t.Helper()
	stream, err := model.Stream(t.Context(), call)
	require.NoError(t, err)
	var parts []fantasy.StreamPart
	for part := range stream {
		parts = append(parts, part)
	}
	return parts
}

func toolStepCall() fantasy.Call {
	return fantasy.Call{
		Tools: []fantasy.Tool{&fantasy.FunctionTool{Name: "echo"}},
		ProviderOptions: fantasy.ProviderOptions{
			openaicompat.Name: &openaicompat.ProviderOptions{},
		},
	}
}

func TestEmptyTurnRetryModel_RetriesSilentToolStep(t *testing.T) {
	t.Parallel()

	inner := &silentToolStepModel{silentFirst: true}
	model := newEmptyTurnRetryModel(inner)

	parts := collectStreamParts(t, model, toolStepCall())

	require.Equal(t, 2, inner.calls, "the silent step must be re-requested once")

	retryOpts, ok := inner.seen[1].ProviderOptions[openaicompat.Name].(*openaicompat.ProviderOptions)
	require.True(t, ok)
	kwargs, ok := retryOpts.ExtraBody["chat_template_kwargs"].(map[string]any)
	require.True(t, ok, "the retry must force the reasoning channel off")
	require.Equal(t, false, kwargs["enable_thinking"])

	firstOpts := inner.seen[0].ProviderOptions[openaicompat.Name].(*openaicompat.ProviderOptions)
	require.Nil(t, firstOpts.ExtraBody, "the original call's options must not be mutated")

	var finishes int
	sawReasoning, sawText := false, false
	for _, part := range parts {
		switch part.Type {
		case fantasy.StreamPartTypeFinish:
			finishes++
		case fantasy.StreamPartTypeReasoningDelta:
			sawReasoning = true
		case fantasy.StreamPartTypeTextDelta:
			sawText = true
		}
	}
	require.Equal(t, 1, finishes, "the retried answer must carry the only finish part")
	require.True(t, sawReasoning, "the silent attempt's reasoning must stay in the stream")
	require.True(t, sawText, "the retry's answer must complete the turn")
}

func TestEmptyTurnRetryModel_TextStepNotRetried(t *testing.T) {
	t.Parallel()

	inner := &silentToolStepModel{}
	model := newEmptyTurnRetryModel(inner)

	parts := collectStreamParts(t, model, toolStepCall())

	require.Equal(t, 1, inner.calls, "a step with text must not be retried")
	require.Len(t, parts, 4)
}

func TestEmptyTurnRetryModel_ToollessCallNotRetried(t *testing.T) {
	t.Parallel()

	inner := &silentToolStepModel{silentFirst: true}
	model := newEmptyTurnRetryModel(inner)

	call := toolStepCall()
	call.Tools = nil
	parts := collectStreamParts(t, model, call)

	require.Equal(t, 1, inner.calls, "a call without tools keeps its silent step")
	require.Equal(t, fantasy.StreamPartTypeFinish, parts[len(parts)-1].Type)
}

func TestEmptyTurnRetryModel_WithoutCompatOptionsNotRetried(t *testing.T) {
	t.Parallel()

	inner := &silentToolStepModel{silentFirst: true}
	model := newEmptyTurnRetryModel(inner)

	call := fantasy.Call{Tools: []fantasy.Tool{&fantasy.FunctionTool{Name: "echo"}}}
	parts := collectStreamParts(t, model, call)

	require.Equal(t, 1, inner.calls, "a step whose options cannot be overridden is left alone")
	require.Equal(t, fantasy.StreamPartTypeFinish, parts[len(parts)-1].Type)
}

func TestNewEmptyTurnRetryModel_Nil(t *testing.T) {
	t.Parallel()
	require.Nil(t, newEmptyTurnRetryModel(nil))
}

// narrationLeakModel streams prose followed by a leaked tool-call JSON
// block in the text channel — Mode B on a thinking-off wire — and ends
// with finish "stop". The second call streams a proper text answer.
type narrationLeakModel struct {
	fakeLanguageModel
	calls int
}

func (m *narrationLeakModel) Stream(_ context.Context, _ fantasy.Call) (fantasy.StreamResponse, error) {
	m.calls++
	if m.calls == 1 {
		return func(yield func(fantasy.StreamPart) bool) {
			_ = yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "t", Delta: "Let me read the config files. "}) &&
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "t", Delta: "```json\n{\"name\":\"read\",\"arguments\":{\"file_path\":\"config.yaml\"}}\n```"}) &&
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
		}, nil
	}
	return func(yield func(fantasy.StreamPart) bool) {
		_ = yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "t"}) &&
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "t", Delta: "done"}) &&
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextEnd, ID: "t"}) &&
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
	}, nil
}

func TestLooksLikeToolCallJSON(t *testing.T) {
	t.Parallel()
	require.True(t, looksLikeToolCallJSON("Sure. ```json\n{\"name\":\"read\",\"arguments\":{\"file_path\":\"x\"}}\n```"))
	require.True(t, looksLikeToolCallJSON("{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}"))
	require.False(t, looksLikeToolCallJSON("The directory contains a README.md and config.yaml."))
	require.False(t, looksLikeToolCallJSON("Partial {\"name\":"))
	require.False(t, looksLikeToolCallJSON(""))
}

func TestEmptyTurnRetryModel_RetriesLeakedTextStep(t *testing.T) {
	t.Parallel()
	inner := &narrationLeakModel{}
	model := newEmptyTurnRetryModel(inner)
	parts := collectStreamParts(t, model, toolStepCall())
	require.Equal(t, 2, inner.calls, "a step whose text is a leaked tool call must be re-requested")
	var finishes int
	sawDone := false
	for _, p := range parts {
		switch p.Type {
		case fantasy.StreamPartTypeFinish:
			finishes++
		case fantasy.StreamPartTypeTextDelta:
			sawDone = sawDone || p.Delta == "done"
		}
	}
	require.Equal(t, 1, finishes)
	require.True(t, sawDone, "the retry's answer must complete the turn")
}

func TestEmptyTurnRetryModel_NormalProseNotRetried(t *testing.T) {
	t.Parallel()
	calls := 0
	inner := &countingStreamModel{stream: func(yield func(fantasy.StreamPart) bool) {
		_ = yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "t", Delta: "The README says the repo is empty."}) &&
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
	}}
	inner.count = &calls
	model := newEmptyTurnRetryModel(inner)
	collectStreamParts(t, model, toolStepCall())
	require.Equal(t, 1, calls, "ordinary prose must not trigger a retry")
}

// countingStreamModel is a fakeLanguageModel that counts Stream calls.
type countingStreamModel struct {
	fakeLanguageModel
	count *int
}

func (m *countingStreamModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	*m.count++
	return m.fakeLanguageModel.Stream(ctx, call)
}

func TestNarratedToolIntent(t *testing.T) {
	t.Parallel()
	for _, s := range []string{
		"Reading the current setup files first.",
		"Let me read the config files.",
		"I'll check the directory listing.",
		"Now let me inspect config.yaml.",
		"first, let me list the directory",
		"Looking at the files now",
		"Checking config.yaml",
	} {
		require.True(t, narratesToolIntent(s), "should detect narration: %q", s)
	}
	for _, s := range []string{
		"The current directory contains a README.md and config.yaml.",
		"The README says the repo is empty.",
		"Here is the summary you asked for.",
		"Done. The task is complete.",
		"",
	} {
		require.False(t, narratesToolIntent(s), "should not detect narration: %q", s)
	}
}

// narratingModel streams a narration of an upcoming tool call and ends with
// finish "stop" — the remote session's Mode B shape on the thinking-off
// wire — then answers with text on the retry.
type narratingModel struct {
	fakeLanguageModel
	calls int
}

func (m *narratingModel) Stream(_ context.Context, _ fantasy.Call) (fantasy.StreamResponse, error) {
	m.calls++
	if m.calls == 1 {
		return func(yield func(fantasy.StreamPart) bool) {
			_ = yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "t"}) &&
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "t", Delta: "Reading the current setup files first."}) &&
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextEnd, ID: "t"}) &&
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
		}, nil
	}
	return func(yield func(fantasy.StreamPart) bool) {
		_ = yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "t"}) &&
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "t", Delta: "done"}) &&
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextEnd, ID: "t"}) &&
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
	}, nil
}

func TestEmptyTurnRetryModel_RetriesNarratedStep(t *testing.T) {
	t.Parallel()
	inner := &narratingModel{}
	model := newEmptyTurnRetryModel(inner)
	parts := collectStreamParts(t, model, toolStepCall())
	require.Equal(t, 2, inner.calls, "a narrated-but-uncalled step must be re-requested")
	var finishes int
	for _, p := range parts {
		if p.Type == fantasy.StreamPartTypeFinish {
			finishes++
		}
	}
	require.Equal(t, 1, finishes, "the retry's answer carries the only finish part")
}

// flakyToolStepModel streams a broken step (no tool calls) on its first
// nBroken calls and a proper tool call afterwards: the retry must keep
// re-requesting until the step comes back whole.
type flakyToolStepModel struct {
	fakeLanguageModel
	calls     int
	nBroken   int
	breakKind string // "empty", "leak", or "narrate"
}

func (m *flakyToolStepModel) Stream(_ context.Context, _ fantasy.Call) (fantasy.StreamResponse, error) {
	m.calls++
	if m.calls <= m.nBroken {
		switch m.breakKind {
		case "leak":
			return func(yield func(fantasy.StreamPart) bool) {
				_ = yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "t", Delta: "```json\n{\"name\":\"read\",\"arguments\":{\"file_path\":\"x\"}}\n```"}) &&
					yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
			}, nil
		case "narrate":
			return func(yield func(fantasy.StreamPart) bool) {
				_ = yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "t", Delta: "Let me read the file."}) &&
					yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
			}, nil
		default:
			return func(yield func(fantasy.StreamPart) bool) {
				_ = yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeReasoningDelta, ID: "r", Delta: "planning"}) &&
					yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
			}, nil
		}
	}
	return func(yield func(fantasy.StreamPart) bool) {
		_ = yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: "call_1", ToolCallName: "read", ToolCallInput: `{"file_path":"x"}`}) &&
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls})
	}, nil
}

func TestEmptyTurnRetryModel_RetriesUntilStepComesBackWhole(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"empty", "leak", "narrate"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			inner := &flakyToolStepModel{nBroken: 2, breakKind: kind}
			model := newEmptyTurnRetryModel(inner)
			parts := collectStreamParts(t, model, toolStepCall())
			require.Equal(t, 3, inner.calls, "two broken attempts must be re-requested until the step comes back whole")
			var finishes int
			sawToolCall := false
			for _, p := range parts {
				switch p.Type {
				case fantasy.StreamPartTypeFinish:
					finishes++
				case fantasy.StreamPartTypeToolCall:
					sawToolCall = true
				}
			}
			require.Equal(t, 1, finishes, "the whole step carries the only finish part")
			require.True(t, sawToolCall, "the turn must end on the model's real tool call")
		})
	}
}

func TestEmptyTurnRetryModel_StopsAtRetryBound(t *testing.T) {
	t.Parallel()
	// Every attempt is broken: the decorator must give up after the bound
	// rather than loop forever, passing the last finish through.
	inner := &flakyToolStepModel{nBroken: 100, breakKind: "empty"}
	model := newEmptyTurnRetryModel(inner)
	parts := collectStreamParts(t, model, toolStepCall())
	require.Equal(t, maxEmptyTurnRetries+1, inner.calls, "the bound is the first attempt plus maxEmptyTurnRetries retries")
	require.Equal(t, fantasy.StreamPartTypeFinish, parts[len(parts)-1].Type)
}
