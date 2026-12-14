package responses_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/klhq/oai-plan-proxy/internal/responses"
)

func codexFields(t *testing.T, body []byte) map[string]json.RawMessage {
	t.Helper()
	var f map[string]json.RawMessage
	if err := json.Unmarshal(body, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestForCodexKeepsTheCallersCacheKey(t *testing.T) {
	body := []byte(`{"model":"m","prompt_cache_key":"caller-key","input":[{"role":"user","content":"hi"}]}`)

	out, key, err := responses.ForCodex(body)

	if err != nil {
		t.Fatal(err)
	}
	if key != "caller-key" || string(codexFields(t, out)["prompt_cache_key"]) != `"caller-key"` {
		t.Fatalf("key = %q, body = %s", key, out)
	}
}

func TestForCodexDerivesOneKeyForTheSameModelAndLeadingDeveloperItems(t *testing.T) {
	turn1 := []byte(`{"model":"m","input":[{"role":"developer","content":"be brief"},{"role":"user","content":"first"}]}`)
	turn2 := []byte(`{"model":"m","input":[{"role":"developer","content":"be brief"},{"role":"user","content":"first"},{"role":"assistant","content":"ok"},{"role":"user","content":"second"}]}`)
	otherPrompt := []byte(`{"model":"m","input":[{"role":"developer","content":"be long"},{"role":"user","content":"first"}]}`)
	otherModel := []byte(`{"model":"n","input":[{"role":"developer","content":"be brief"},{"role":"user","content":"first"}]}`)

	out1, k1, err1 := responses.ForCodex(turn1)
	_, k2, err2 := responses.ForCodex(turn2)
	_, k3, err3 := responses.ForCodex(otherPrompt)
	_, k4, err4 := responses.ForCodex(otherModel)

	for _, err := range []error{err1, err2, err3, err4} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(k1) != len("opp-")+32 || k1[:4] != "opp-" {
		t.Fatalf("key = %q, want opp- and 32 hex characters", k1)
	}
	if k1 != k2 {
		t.Errorf("a later turn got key %q, want %q", k2, k1)
	}
	if k3 == k1 || k4 == k1 {
		t.Errorf("another prompt or model shared key %q", k1)
	}
	if got := string(codexFields(t, out1)["prompt_cache_key"]); got != `"`+k1+`"` {
		t.Errorf("prompt_cache_key = %s, want %q", got, k1)
	}
}

func TestForCodexMovesInstructionsIntoALeadingDeveloperItem(t *testing.T) {
	withInstructions := []byte(`{"model":"m","instructions":"be brief","input":[{"role":"user","content":"first"}]}`)
	asItem := []byte(`{"model":"m","input":[{"role":"developer","content":[{"type":"input_text","text":"be brief"}]},{"role":"user","content":"first"}]}`)

	out, key, err := responses.ForCodex(withInstructions)
	_, itemKey, itemErr := responses.ForCodex(asItem)

	if err != nil || itemErr != nil {
		t.Fatal(err, itemErr)
	}
	f := codexFields(t, out)
	if _, ok := f["instructions"]; ok {
		t.Errorf("instructions still at the top level: %s", out)
	}
	var input []map[string]any
	if err := json.Unmarshal(f["input"], &input); err != nil || len(input) != 2 || input[0]["role"] != "developer" {
		t.Fatalf("input = %s, want the instructions as the first developer item", f["input"])
	}
	if key != itemKey {
		t.Errorf("key %q differs from the key %q of the same prompt sent as an item", key, itemKey)
	}
}

func TestForCodexDerivesTheDocumentedSHA256Key(t *testing.T) {
	model := `"m"`
	dev := `{"role":"developer","content":"be brief"}`
	body := []byte(`{"model":` + model + `,"input":[` + dev + `,{"role":"user","content":"hi"}]}`)
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s%d:%s", len(model), model, len(dev), dev)))
	want := "opp-" + hex.EncodeToString(sum[:])[:32]

	_, key, err := responses.ForCodex(body)

	if err != nil || key != want {
		t.Fatalf("key = %q, %v; want %q", key, err, want)
	}
}
