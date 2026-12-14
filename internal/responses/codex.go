package responses

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// ForCodex prepares a sanitized body for the Codex backend and returns the
// cache key it carries in prompt_cache_key. The backend caches a prompt
// prefix reliably only when the request names a key, so a request without
// one gets a key derived from its model and leading developer items: every
// turn of one conversation, and every request with the same system prompt,
// then shares it.
func ForCodex(body []byte) ([]byte, string, error) {
	var f map[string]json.RawMessage
	if err := json.Unmarshal(body, &f); err != nil {
		return nil, "", fmt.Errorf("decode request: %w", err)
	}
	if err := moveInstructions(f); err != nil {
		return nil, "", err
	}
	var key string
	_ = json.Unmarshal(f["prompt_cache_key"], &key)
	if key == "" {
		key = derivedKey(f)
		f["prompt_cache_key"], _ = json.Marshal(key)
	}
	out, err := json.Marshal(f)
	if err != nil {
		return nil, "", fmt.Errorf("encode request: %w", err)
	}
	return out, key, nil
}

// derivedKey hashes the model and the developer items that open the input.
// Each part is written with its length first, so no two different inputs
// serialize alike.
func derivedKey(f map[string]json.RawMessage) string {
	h := sha256.New()
	write := func(b []byte) { fmt.Fprintf(h, "%d:%s", len(b), b) }
	write(f["model"])
	var items []json.RawMessage
	_ = json.Unmarshal(f["input"], &items)
	for _, raw := range items {
		var item struct {
			Role string `json:"role"`
		}
		if json.Unmarshal(raw, &item) != nil || item.Role != "developer" {
			break
		}
		write(raw)
	}
	return "opp-" + hex.EncodeToString(h.Sum(nil))[:32]
}

// developerItem is an input message in the field order the Responses API
// documents, so a moved instruction serializes like one a caller sent.
type developerItem struct {
	Role    string        `json:"role"`
	Content []contentPart `json:"content"`
}

type contentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// moveInstructions turns a top-level instructions string into the first
// input item. The Codex backend places instructions after the input, so
// the prompt prefix would change on every turn and miss the cache.
func moveInstructions(f map[string]json.RawMessage) error {
	raw, ok := f["instructions"]
	if !ok {
		return nil
	}
	delete(f, "instructions")
	var text string
	if json.Unmarshal(raw, &text) != nil || text == "" {
		return nil
	}
	item, err := json.Marshal(developerItem{Role: "developer", Content: []contentPart{{Type: "input_text", Text: text}}})
	if err != nil {
		return fmt.Errorf("encode instructions: %w", err)
	}
	var items []json.RawMessage
	if in, ok := f["input"]; ok {
		if err := json.Unmarshal(in, &items); err != nil {
			return fmt.Errorf("decode input: %w", err)
		}
	}
	f["input"], err = json.Marshal(append([]json.RawMessage{item}, items...))
	if err != nil {
		return fmt.Errorf("encode input: %w", err)
	}
	return nil
}
