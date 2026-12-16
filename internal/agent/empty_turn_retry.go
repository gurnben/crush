package agent

import (
	"context"
	"log/slog"
	"maps"
	"strings"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
)

// emptyTurnRetryModel re-requests a tool step that came back silent. Some
// OpenAI-compatible servers — gufo's loom path with a thinking-default chat
// template is the observed case — open the reply inside the reasoning
// channel; the model then writes its tool call into that channel and the
// step completes with empty content, no tool calls, and finish_reason
// "stop". Fantasy ends the turn on exactly such a step, so the session
// looks like it halted after one turn. The retry re-requests the step once
// with the reasoning channel explicitly disabled, the one setting measured
// to keep tool steps whole.
type emptyTurnRetryModel struct {
	fantasy.LanguageModel
}

func newEmptyTurnRetryModel(m fantasy.LanguageModel) fantasy.LanguageModel {
	if m == nil {
		return nil
	}
	return emptyTurnRetryModel{LanguageModel: m}
}

// Stream implements [fantasy.LanguageModel].
func (m emptyTurnRetryModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	inner, err := m.LanguageModel.Stream(ctx, call)
	if err != nil {
		return nil, err
	}
	retryCall, canRetry := thinkingOffCall(call)
	return func(yield func(fantasy.StreamPart) bool) {
		sawText, sawToolCall := false, false
		leakedCall := false
		heldFinish, held := fantasy.StreamPart{}, false
		textBuf := strings.Builder{}
		inner(func(part fantasy.StreamPart) bool {
			switch part.Type {
			case fantasy.StreamPartTypeTextDelta, fantasy.StreamPartTypeTextStart:
				sawText = true
				if len(call.Tools) > 0 {
					textBuf.WriteString(part.Delta)
					if !leakedCall && looksLikeToolCallJSON(textBuf.String()) {
						leakedCall = true
					}
				}
			case fantasy.StreamPartTypeToolCall:
				sawToolCall = true
			case fantasy.StreamPartTypeFinish:
				if canRetry && !sawToolCall && len(call.Tools) > 0 && (!sawText || leakedCall) {
					held, heldFinish = true, part
					return true
				}
			}
			return yield(part)
		})
		if !held {
			return
		}
		// The step streamed nothing but reasoning, or text that is really
		// a leaked tool call in JSON form: re-request it once with the
		// reasoning channel off. The silent attempt's reasoning stays in
		// the transcript; the retry's answer completes the turn. A retry
		// that is empty again is passed through as it came.
		if leakedCall {
			slog.Info("Tool step ended with leaked tool-call JSON in text; retrying with the reasoning channel disabled")
		} else {
			slog.Info("Tool step ended with no content and no tool calls; retrying with the reasoning channel disabled")
		}
		retry, err := m.LanguageModel.Stream(ctx, retryCall)
		if err != nil {
			yield(heldFinish)
			return
		}
		retry(yield)
	}, nil
}

// thinkingOffCall copies call with the OpenAI-compatible options forcing
// the chat template's reasoning channel off and dropping the effort that
// would imply it is on. The second result reports whether the call carries
// options the override can reach; without them the step would be retried
// identically, so there is nothing to retry.
func thinkingOffCall(call fantasy.Call) (fantasy.Call, bool) {
	data, ok := call.ProviderOptions[openaicompat.Name]
	if !ok {
		return call, false
	}
	opts, ok := data.(*openaicompat.ProviderOptions)
	if !ok || opts == nil {
		return call, false
	}
	extra := maps.Clone(opts.ExtraBody)
	if extra == nil {
		extra = make(map[string]any)
	}
	kwargs, _ := extra["chat_template_kwargs"].(map[string]any)
	merged := maps.Clone(kwargs)
	if merged == nil {
		merged = make(map[string]any)
	}
	merged["enable_thinking"] = false
	extra["chat_template_kwargs"] = merged

	updated := *opts
	updated.ExtraBody = extra
	// reasoning_effort implies thinking on; a server that validates the
	// pair (gufo) rejects the request when the channel is being forced
	// off, and effort shapes a channel that is not open anyway.
	updated.ReasoningEffort = nil

	out := call
	out.ProviderOptions = maps.Clone(call.ProviderOptions)
	out.ProviderOptions[openaicompat.Name] = &updated
	return out, true
}

// looksLikeToolCallJSON reports whether the text streamed so far ends with
// what a leaked tool call looks like on this model: a JSON object with
// "name" and "arguments" keys, optionally inside a markdown code fence,
// optionally preceded by narration. The gufo loom path writes these into
// the reasoning channel (Mode A) or, with thinking off, directly into the
// content channel as visible text (Mode B). Detecting Mode B lets the
// retry fire on a step that narrates then stops instead of calling.
func looksLikeToolCallJSON(text string) bool {
	t := strings.TrimRight(text, " \t\r\n")
	// The model often writes ```json ... ```; the object may sit inside the
	// fence or directly in the text. Try both endings.
	for _, candidate := range []string{t, strings.TrimRight(strings.TrimSuffix(t, "```"), " \t\r\n")} {
		if toolCallObjectComplete(candidate) {
			return true
		}
	}
	return false
}

// toolCallObjectComplete reports whether text ends with a complete JSON
// object carrying the "name" and "arguments" keys of a tool call. The
// outermost object is the one that matters: nested argument objects also
// open with "{", so the scan starts at the first brace.
func toolCallObjectComplete(text string) bool {
	i := strings.Index(text, "{")
	if i < 0 {
		return false
	}
	obj := text[i:]
	if !strings.Contains(obj, "\"name\"") || !strings.Contains(obj, "\"arguments\"") {
		return false
	}
	// Only a complete object counts; a partially streamed one will match
	// on a later delta.
	return strings.HasSuffix(obj, "}")
}
