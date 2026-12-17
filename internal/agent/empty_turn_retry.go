package agent

import (
	"context"
	"log/slog"
	"maps"
	"strings"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
)

// maxEmptyTurnRetries bounds how many times a broken tool step is
// re-requested. The leak is stochastic: each attempt independently comes
// back whole or broken, so a bound of a few attempts turns a per-step
// failure rate into a much smaller one without risking an unbounded loop
// on a server that is broken in a way no retry can fix.
const maxEmptyTurnRetries = 4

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
		leakedCall, narratedIntent := false, false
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
					if !narratedIntent && narratesToolIntent(textBuf.String()) {
						narratedIntent = true
					}
				}
			case fantasy.StreamPartTypeToolCall:
				sawToolCall = true
			case fantasy.StreamPartTypeFinish:
				if canRetry && !sawToolCall && len(call.Tools) > 0 && (!sawText || leakedCall || narratedIntent) {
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
		// a leaked tool call in JSON form, or a narration of a call that
		// never arrived: re-request it with the reasoning channel off.
		// The leak is stochastic per attempt, so one retry is not enough:
		// the retry itself can come back silent, leak again, or narrate
		// again. Keep re-requesting while the step stays broken, up to a
		// bound, and pass the last attempt through as it came. The
		// silent attempts' reasoning stays in the transcript.
		if leakedCall {
			slog.Info("Tool step ended with leaked tool-call JSON in text; retrying with the reasoning channel disabled")
		} else if narratedIntent {
			slog.Info("Tool step ended with narration of a tool call but no tool calls; retrying with the reasoning channel disabled")
		} else {
			slog.Info("Tool step ended with no content and no tool calls; retrying with the reasoning channel disabled")
		}
		for attempt := 0; attempt < maxEmptyTurnRetries; attempt++ {
			retry, err := m.LanguageModel.Stream(ctx, retryCall)
			if err != nil {
				yield(heldFinish)
				return
			}
			retryText := strings.Builder{}
			retryHadToolCall := false
			retrySawFinish := false
			var heldRetry *fantasy.StreamPart
			retry(func(part fantasy.StreamPart) bool {
				switch part.Type {
				case fantasy.StreamPartTypeTextDelta, fantasy.StreamPartTypeTextStart:
					retryText.WriteString(part.Delta)
				case fantasy.StreamPartTypeToolCall:
					retryHadToolCall = true
				case fantasy.StreamPartTypeFinish:
					retrySawFinish = true
					if !retryHadToolCall && len(call.Tools) > 0 &&
						(retryText.Len() == 0 || looksLikeToolCallJSON(retryText.String()) || narratesToolIntent(retryText.String())) {
						held := part
						heldRetry = &held
						return true
					}
				}
				return yield(part)
			})
			if !retrySawFinish || heldRetry == nil {
				return
			}
			// This retry is broken too; hold its finish and try again.
			heldFinish = *heldRetry
			if attempt+1 < maxEmptyTurnRetries {
				slog.Info("Retry of the tool step is still broken; re-requesting again")
			}
		}
		yield(heldFinish)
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

// narratesToolIntent reports whether the text streamed so far ends with a
// narration of an upcoming tool call that never arrived: a sentence in the
// present or future tense announcing a read, list, search, run, or similar
// action on a file or directory. The gufo loom path with the reasoning
// channel open produces these on agentic turns: the model writes "Let me
// read the config files" or "Reading the current setup files first." and
// then ends the step with finish "stop" instead of emitting the call. A
// step whose text is such a narration, with no tool call, is retried the
// same way as a leaked one. Ordinary prose that merely mentions files does
// not match: the narration must end the text, in a verb phrase that names
// the action.
func narratesToolIntent(text string) bool {
	t := strings.TrimRight(text, " \t\r\n`*.")
	if t == "" {
		return false
	}
	// Only the last sentence is examined: the narration that ends the step
	// is the one that matters. Sentence boundaries are newlines and
	// terminal punctuation followed by whitespace or end of text; a period
	// inside a filename or identifier is not a boundary.
	if i := lastSentenceStart(t); i > 0 {
		t = strings.TrimLeft(t[i:], " \t")
	}
	lower := strings.ToLower(strings.TrimSpace(t))
	// Strip a leading discourse adverb ("Now", "First", "Next", "Then")
	// before matching the narration prefixes.
	for _, adv := range []string{"now", "first", "next", "then", "okay", "ok", "alright", "so"} {
		trimmed := strings.TrimLeft(lower, " \t")
		if strings.HasPrefix(trimmed, adv+" ") || strings.HasPrefix(trimmed, adv+",") {
			lower = strings.TrimLeft(strings.TrimPrefix(trimmed, adv), " \t,")
			break
		}
	}
	for _, prefix := range []string{
		"let me ", "i'll ", "i will ", "let's ",
		"i should ", "i need to ",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	// Gerund openers: "Reading the config files", "Checking the directory".
	gerunds := []string{
		"reading ", "listing ", "checking ", "looking ", "searching ",
		"running ", "executing ", "opening ", "fetching ", "inspecting ",
		"examining ", "reviewing ", "scanning ", "browsing ", "viewing ",
		"finding ", "locating ", "grep", "cat ", "ls ", "head ", "tail ",
	}
	for _, g := range gerunds {
		if strings.HasPrefix(lower, g) {
			return true
		}
	}
	return false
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

// lastSentenceStart returns the index just past the last sentence boundary
// in text, or 0 when there is none. A boundary is a newline, or terminal
// punctuation (".", "!", "?") followed by whitespace or the end of the
// text. Punctuation inside a word (a filename's dot, an identifier's
// period) is not a boundary, so "Now let me inspect config.yaml." keeps
// its whole sentence.
func lastSentenceStart(text string) int {
	start := 0
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\n':
			start = i + 1
		case '.', '!', '?':
			if i+1 >= len(text) || text[i+1] == ' ' || text[i+1] == '\t' {
				start = i + 1
			}
		}
	}
	return start
}
