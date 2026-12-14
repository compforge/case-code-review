package transcript

import (
	"encoding/json"
	"testing"
)

// +case=New and pre-split v2 records report the same prompt size with cache reads and writes.
func TestUsageRecording(t *testing.T) {
	want := Usage{Input: 2, CacheRead: 3, CacheWrite: 4, Output: 5, Reasoning: 2, TotalTokens: 14}
	current, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(current, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["input"] != float64(2) || fields["prompt_tokens"] != float64(9) {
		t.Fatalf("record=%s", current)
	}
	previous := []byte(`{"input":5,"cache_read":3,"cache_write":4,"output":5,"reasoning":2,"total_tokens":14}`)
	for _, data := range [][]byte{previous, current} {
		var got Usage
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		if got != want || got.PromptTokens() != 9 {
			t.Fatalf("usage=%+v for %s", got, data)
		}
	}
}
