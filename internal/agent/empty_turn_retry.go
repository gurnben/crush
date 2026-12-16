package agent

import (
	"context"
	"log/slog"
	"maps"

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
		heldFinish, held := fantasy.StreamPart{}, false
		inner(func(part fantasy.StreamPart) bool {
			switch part.Type {
			case fantasy.StreamPartTypeTextDelta, fantasy.StreamPartTypeTextStart:
				sawText = true
			case fantasy.StreamPartTypeToolCall:
				sawToolCall = true
			case fantasy.StreamPartTypeFinish:
				if canRetry && !sawText && !sawToolCall && len(call.Tools) > 0 {
					held, heldFinish = true, part
					return true
				}
			}
			return yield(part)
		})
		if !held {
			return
		}
		// The step streamed nothing but reasoning (or nothing at all):
		// re-request it once with the reasoning channel off. The silent
		// attempt's reasoning stays in the transcript; the retry's answer
		// completes the turn. A retry that is empty again is passed
		// through as it came.
		slog.Info("Tool step ended with no content and no tool calls; retrying with the reasoning channel disabled")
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
