package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"
)

// createdAt is the creation time every scripted response carries.
const createdAt = 1765000000

// request is the part of an upstream Responses request the fake reads.
type request struct {
	Model  string `json:"model"`
	Stream *bool  `json:"stream"`
	Store  *bool  `json:"store"`
	Text   struct {
		Format struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"format"`
	} `json:"text"`
	Tools []tool `json:"tools"`
}

type tool struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

// scenario is one scripted upstream answer. check, when set, returns why a
// request does not fit the scenario, so a proxy that translated it wrongly
// fails the test instead of passing on a canned answer.
type scenario struct {
	check func(request) string
	play  func(w http.ResponseWriter, r *http.Request, s *stream)
}

// scenarios maps a model name to the answer upstream plays for it. A test
// picks its scenario with the model it asks for.
var scenarios = map[string]scenario{
	"text": {play: func(_ http.ResponseWriter, _ *http.Request, s *stream) {
		s.begin()
		s.message("Hello from the fake upstream.", "completed")
		s.end("completed", "")
	}},
	"tool": {check: needsTool, play: func(_ http.ResponseWriter, _ *http.Request, s *stream) {
		s.begin()
		s.call("get_weather", `{"city":"Paris"}`, true, "completed")
		s.end("completed", "")
	}},
	// Codex sends the arguments of parallel calls only with the finished
	// call, never as deltas.
	"parallel-tools": {check: needsTool, play: func(_ http.ResponseWriter, _ *http.Request, s *stream) {
		s.begin()
		s.call("get_weather", `{"city":"Paris"}`, false, "completed")
		s.call("get_weather", `{"city":"Tokyo"}`, false, "completed")
		s.end("completed", "")
	}},
	"incomplete-content_filter":         cutShort("content_filter", false),
	"incomplete-max_output_tokens":      cutShort("max_output_tokens", false),
	"incomplete-content_filter-tool":    cutShort("content_filter", true),
	"incomplete-max_output_tokens-tool": cutShort("max_output_tokens", true),
	"structured": {check: needsSchema, play: func(_ http.ResponseWriter, _ *http.Request, s *stream) {
		s.begin()
		s.message(`{"city":"Paris","temperature_c":18}`, "completed")
		s.end("completed", "")
	}},
	"usage-limit-http": {play: func(w http.ResponseWriter, _ *http.Request, _ *stream) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
			"type":    "usage_limit_reached",
			"message": "The usage limit has been reached",
			// Soon, so a client that wrongly retries does so at once.
			"resets_at": time.Now().Add(2 * time.Second).Unix(),
		}})
	}},
	"usage-limit-event": {play: func(_ http.ResponseWriter, _ *http.Request, s *stream) {
		s.begin()
		s.fail("subscription_sharing_usage_limit_exceeded", "The usage limit has been reached")
	}},
	"fail-after-output": {play: func(_ http.ResponseWriter, _ *http.Request, s *stream) {
		s.begin()
		s.message("Hello fr", "")
		s.fail("server_error", "The model failed partway through its answer.")
	}},
	// quiet sends nothing at all, not even headers, until the proxy gives up.
	"quiet": {play: func(_ http.ResponseWriter, r *http.Request, _ *stream) {
		<-r.Context().Done()
	}},
	"quiet-after-output": {play: func(_ http.ResponseWriter, r *http.Request, s *stream) {
		s.begin()
		s.message("Hello fr", "")
		<-r.Context().Done()
	}},
}

// cutShort plays a response that stops early for reason, as a text answer
// or as a tool call whose arguments were truncated.
func cutShort(reason string, withTool bool) scenario {
	sc := scenario{play: func(_ http.ResponseWriter, _ *http.Request, s *stream) {
		s.begin()
		if withTool {
			s.call("get_weather", `{"city":"Pa`, true, "incomplete")
		} else {
			s.message("Hello fr", "incomplete")
		}
		s.end("incomplete", reason)
	}}
	if withTool {
		sc.check = needsTool
	}
	return sc
}

func needsTool(r request) string {
	if !slices.ContainsFunc(r.Tools, func(t tool) bool { return t.Type == "function" && t.Name == "get_weather" }) {
		return "a function tool named get_weather in the Responses shape"
	}
	return ""
}

func needsSchema(r request) string {
	if r.Text.Format.Type != "json_schema" || r.Text.Format.Name == "" {
		return "text.format with type json_schema and a name"
	}
	return ""
}

// upstream is the fake ChatGPT plan Responses route.
type upstream struct{}

func newUpstream() http.Handler { return upstream{} }

func (upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/responses" {
		reject(w, http.StatusNotFound, "no route "+r.Method+" "+r.URL.Path)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+accessToken {
		reject(w, http.StatusUnauthorized, "wrong access token")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		reject(w, http.StatusBadRequest, err.Error())
		return
	}
	var req request
	if err := json.Unmarshal(body, &req); err != nil {
		reject(w, http.StatusBadRequest, "body is not JSON: "+err.Error())
		return
	}
	// The plan route only streams and never stores, so the proxy must
	// always ask for exactly that.
	if req.Stream == nil || !*req.Stream || req.Store == nil || *req.Store {
		reject(w, http.StatusBadRequest, "the request must set stream true and store false")
		return
	}
	sc, ok := scenarios[req.Model]
	if !ok {
		reject(w, http.StatusBadRequest, "no scenario for model "+req.Model)
		return
	}
	if sc.check != nil {
		if want := sc.check(req); want != "" {
			reject(w, http.StatusBadRequest, "scenario "+req.Model+" needs "+want+": "+string(body))
			return
		}
	}
	sc.play(w, r, &stream{w: w, model: req.Model, output: []any{}})
}

// reject answers with an error the tests can tell apart from the proxy's
// own: its code is fake_upstream.
func reject(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"message": "fake upstream: " + message,
		"type":    "invalid_request_error",
		"code":    "fake_upstream",
	}})
}

// stream writes Responses stream events the way the plan route sends
// them.
type stream struct {
	w       http.ResponseWriter
	model   string
	seq     int
	started bool
	// output holds the finished output items.
	output []any
}

func (s *stream) event(typ string, fields map[string]any) {
	if !s.started {
		s.started = true
		s.w.Header().Set("Content-Type", "text/event-stream")
		s.w.WriteHeader(http.StatusOK)
	}
	fields["type"] = typ
	fields["sequence_number"] = s.seq
	s.seq++
	b, _ := json.Marshal(fields)
	fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", typ, b)
	s.w.(http.Flusher).Flush()
}

func (s *stream) response(status string) map[string]any {
	r := map[string]any{
		"id":                  "resp_sdk",
		"object":              "response",
		"created_at":          createdAt,
		"status":              status,
		"model":               s.model,
		"output":              s.output,
		"parallel_tool_calls": true,
		"tool_choice":         "auto",
		"tools":               []any{},
		"text":                map[string]any{"format": map[string]any{"type": "text"}},
		"error":               nil,
		"incomplete_details":  nil,
		"instructions":        nil,
		"metadata":            map[string]any{},
		"usage":               nil,
	}
	if status == "completed" || status == "incomplete" {
		r["usage"] = map[string]any{
			"input_tokens":          12,
			"input_tokens_details":  map[string]any{"cached_tokens": 4, "cache_write_tokens": 0},
			"output_tokens":         7,
			"output_tokens_details": map[string]any{"reasoning_tokens": 0},
			"total_tokens":          19,
		}
	}
	return r
}

// begin opens the response. Neither event is output, so the proxy still
// holds the stream back after them.
func (s *stream) begin() {
	s.event("response.created", map[string]any{"response": s.response("in_progress")})
	s.event("response.in_progress", map[string]any{"response": s.response("in_progress")})
}

// pieces splits text into the deltas it streams as.
func pieces(text string) []string {
	var out []string
	for len(text) > 5 {
		out = append(out, text[:5])
		text = text[5:]
	}
	if text != "" {
		out = append(out, text)
	}
	return out
}

// message streams an assistant message. An empty status stops after the
// text deltas, as an answer that breaks off would.
func (s *stream) message(text, status string) {
	idx := len(s.output)
	id := fmt.Sprintf("msg_%d", idx+1)
	item := func(status string, content []any) map[string]any {
		return map[string]any{"id": id, "type": "message", "role": "assistant", "status": status, "content": content}
	}
	part := func(text string) map[string]any {
		return map[string]any{"type": "output_text", "text": text, "annotations": []any{}}
	}
	at := map[string]any{"item_id": id, "output_index": idx, "content_index": 0}
	with := func(extra map[string]any) map[string]any {
		m := map[string]any{}
		for k, v := range at {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	s.event("response.output_item.added", map[string]any{"output_index": idx, "item": item("in_progress", []any{})})
	s.event("response.content_part.added", with(map[string]any{"part": part("")}))
	for _, p := range pieces(text) {
		s.event("response.output_text.delta", with(map[string]any{"delta": p, "logprobs": []any{}}))
	}
	if status == "" {
		return
	}
	s.event("response.output_text.done", with(map[string]any{"text": text, "logprobs": []any{}}))
	s.event("response.content_part.done", with(map[string]any{"part": part(text)}))
	done := item(status, []any{part(text)})
	s.event("response.output_item.done", map[string]any{"output_index": idx, "item": done})
	s.output = append(s.output, done)
}

// call streams a function call. With deltas false the arguments arrive only
// with the finished call.
func (s *stream) call(name, args string, deltas bool, status string) {
	idx := len(s.output)
	id := fmt.Sprintf("fc_%d", idx+1)
	item := func(status, args string) map[string]any {
		return map[string]any{"id": id, "type": "function_call", "status": status,
			"call_id": fmt.Sprintf("call_%d", idx+1), "name": name, "arguments": args}
	}
	s.event("response.output_item.added", map[string]any{"output_index": idx, "item": item("in_progress", "")})
	if deltas {
		for _, p := range pieces(args) {
			s.event("response.function_call_arguments.delta", map[string]any{"item_id": id, "output_index": idx, "delta": p})
		}
		s.event("response.function_call_arguments.done", map[string]any{"item_id": id, "output_index": idx, "arguments": args})
	}
	done := item(status, args)
	s.event("response.output_item.done", map[string]any{"output_index": idx, "item": done})
	s.output = append(s.output, done)
}

// end finishes the response as completed, or as incomplete for reason.
func (s *stream) end(status, reason string) {
	r := s.response(status)
	if reason != "" {
		r["incomplete_details"] = map[string]any{"reason": reason}
	}
	s.event("response."+status, map[string]any{"response": r})
}

// fail ends the response as failed with code.
func (s *stream) fail(code, message string) {
	r := s.response("failed")
	r["error"] = map[string]any{"code": code, "message": message}
	s.event("response.failed", map[string]any{"response": r})
}
