package chat_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/klhq/oai-plan-proxy/internal/chat"
	"github.com/klhq/oai-plan-proxy/internal/responses"
)

// event builds a Responses stream event from its JSON data.
func event(data string) responses.Event {
	var head struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal([]byte(data), &head)
	return responses.Event{Data: []byte(data), Type: head.Type}
}

const created = `{"type":"response.created","response":{"id":"resp_1","created_at":1763800000,"model":"gpt-a","status":"in_progress","output":[]}}`

// feed runs events through a new streamer and collects every chunk.
func feed(t *testing.T, includeUsage bool, events ...string) []json.RawMessage {
	t.Helper()
	s := chat.NewStreamer(includeUsage)
	var chunks []json.RawMessage
	for _, e := range events {
		for _, c := range s.Chunks(event(e)) {
			chunks = append(chunks, c)
		}
	}
	return chunks
}

func TestTextDeltasStreamAsARoleChunkThenContentChunks(t *testing.T) {
	chunks := feed(t, false, created,
		`{"type":"response.output_text.delta","delta":"Hel"}`,
		`{"type":"response.output_text.delta","delta":"lo"}`)

	if len(chunks) != 3 {
		t.Fatalf("got %d chunks %s, want a role chunk and two content chunks", len(chunks), chunks)
	}
	head := `"id":"resp_1","object":"chat.completion.chunk","created":1763800000,"model":"gpt-a"`
	assertJSON(t, "chunk 0", chunks[0], `{`+head+`,"choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`)
	assertJSON(t, "chunk 1", chunks[1], `{`+head+`,"choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}`)
	assertJSON(t, "chunk 2", chunks[2], `{`+head+`,"choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}`)
}

const completedWithUsage = `{"type":"response.completed","response":{"id":"resp_1","created_at":1763800000,"model":"gpt-a","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}}`

func TestCompletionEndsWithAFinishChunkAndAUsageChunkWhenAsked(t *testing.T) {
	text := `{"type":"response.output_text.delta","delta":"Hi"}`

	plain := feed(t, false, created, text, completedWithUsage)
	withUsage := feed(t, true, created, text, completedWithUsage)

	head := `"id":"resp_1","object":"chat.completion.chunk","created":1763800000,"model":"gpt-a"`
	finish := `{` + head + `,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
	if len(plain) != 3 {
		t.Fatalf("without include_usage: %d chunks %s, want role, content, finish", len(plain), plain)
	}
	assertJSON(t, "finish chunk", plain[2], finish)
	if len(withUsage) != 4 {
		t.Fatalf("with include_usage: %d chunks %s, want role, content, finish, usage", len(withUsage), withUsage)
	}
	assertJSON(t, "usage chunk", withUsage[3], `{`+head+`,"choices":[],
		"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7,
			"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}}`)
}

func TestFunctionCallsStreamAsIndexedToolCallDeltas(t *testing.T) {
	chunks := feed(t, false, created,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","delta":"thinking"}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"{\"city\":"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"\"Taipei\"}"}`,
		`{"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"fc_2","call_id":"call_2","name":"get_time","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_2","output_index":2,"delta":"{}"}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"function_call","call_id":"call_1"}]}}`)

	head := `"id":"resp_1","object":"chat.completion.chunk","created":1763800000,"model":"gpt-a"`
	d := func(delta, finish string) string {
		return `{` + head + `,"choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + finish + `}]}`
	}
	want := []string{
		d(`{"role":"assistant"}`, `null`),
		d(`{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":""}}]}`, `null`),
		d(`{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}`, `null`),
		d(`{"tool_calls":[{"index":0,"function":{"arguments":"\"Taipei\"}"}}]}`, `null`),
		d(`{"tool_calls":[{"index":1,"id":"call_2","type":"function","function":{"name":"get_time","arguments":""}}]}`, `null`),
		d(`{"tool_calls":[{"index":1,"function":{"arguments":"{}"}}]}`, `null`),
		d(`{}`, `"tool_calls"`),
	}
	if len(chunks) != len(want) {
		t.Fatalf("got %d chunks:\n%s\nwant %d", len(chunks), chunks, len(want))
	}
	for i := range want {
		assertJSON(t, fmt.Sprintf("chunk %d", i), chunks[i], want[i])
	}
}

func TestAnIncompleteResponseEndsWithAFinishChunkCarryingItsReason(t *testing.T) {
	incomplete := `{"type":"response.incomplete","response":{"id":"resp_1","created_at":1763800000,"model":"gpt-a","status":"incomplete","incomplete_details":{"reason":"content_filter"},"output":[]}}`

	chunks := feed(t, false, created, `{"type":"response.output_text.delta","delta":"Hi"}`, incomplete)

	if len(chunks) != 3 {
		t.Fatalf("got %d chunks %s, want role, content, finish", len(chunks), chunks)
	}
	head := `"id":"resp_1","object":"chat.completion.chunk","created":1763800000,"model":"gpt-a"`
	assertJSON(t, "finish chunk", chunks[2], `{`+head+`,"choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`)
}

const (
	callAdded = `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":""}}`
	callDone  = `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"Taipei\"}"}}`
)

// argumentsSent joins the arguments every tool_calls delta for index i
// carried.
func argumentsSent(t *testing.T, chunks []json.RawMessage, i int) string {
	t.Helper()
	var all string
	for _, c := range chunks {
		var ch struct {
			Choices []struct {
				Delta struct {
					ToolCalls []struct {
						Index    int `json:"index"`
						Function struct {
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(c, &ch); err != nil {
			t.Fatalf("chunk %s: %v", c, err)
		}
		for _, choice := range ch.Choices {
			for _, tc := range choice.Delta.ToolCalls {
				if tc.Index == i {
					all += tc.Function.Arguments
				}
			}
		}
	}
	return all
}

// Upstream can send a call's arguments only on output_item.done, as Codex
// does for parallel calls.
func TestArgumentsThatArriveOnlyWhenTheCallIsDoneAreStreamed(t *testing.T) {
	chunks := feed(t, false, created, callAdded, callDone)

	if got := argumentsSent(t, chunks, 0); got != `{"city":"Taipei"}` {
		t.Fatalf("arguments streamed = %q, want the full arguments from output_item.done", got)
	}
}

func TestOnlyTheArgumentsNotYetStreamedAreSentWhenTheCallIsDone(t *testing.T) {
	chunks := feed(t, false, created, callAdded,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"city\":"}`,
		callDone)

	if got := argumentsSent(t, chunks, 0); got != `{"city":"Taipei"}` {
		t.Fatalf("arguments streamed = %q, want each part once", got)
	}
}

func TestACallStreamedInFullSendsNothingMoreWhenDone(t *testing.T) {
	plain := feed(t, false, created, callAdded,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"city\":\"Taipei\"}"}`)
	withDone := feed(t, false, created, callAdded,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"city\":\"Taipei\"}"}`,
		callDone)

	if len(withDone) != len(plain) {
		t.Fatalf("output_item.done added chunks %s, want none", withDone[len(plain):])
	}
}

func TestACallFirstSeenWhenDoneIsStreamedWhole(t *testing.T) {
	chunks := feed(t, false, created, callDone)

	if len(chunks) != 2 {
		t.Fatalf("got %d chunks %s, want role and one tool call", len(chunks), chunks)
	}
	head := `"id":"resp_1","object":"chat.completion.chunk","created":1763800000,"model":"gpt-a"`
	assertJSON(t, "tool call chunk", chunks[1], `{`+head+`,"choices":[{"index":0,"delta":{"tool_calls":[
		{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Taipei\"}"}}]},"finish_reason":null}]}`)
}
