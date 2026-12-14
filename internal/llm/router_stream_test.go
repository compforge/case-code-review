package llm

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// +case=`Once a delta reaches the caller a broken SSE connection cannot silently restart at a second endpoint.`
func TestRouterNeverReplaysPublishedOutput(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"model":"a","choices":[{"index":0,"delta":{"content":"partial"}}]}`+"\n\n")
	}))
	defer first.Close()
	var fallback atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fallback.Add(1); http.Error(w, "unexpected", 500) }))
	defer second.Close()
	client := NewRouter([]ResolvedEndpoint{{URL: first.URL, Model: "a"}, {URL: second.URL, Model: "b"}}, RoutingOptions{})
	res, err := Call(t.Context(), client, chat.LLMRequest{Messages: []chat.Message{chat.UserMsg("hello")}})
	if err == nil || fallback.Load() != 0 || res == nil || res.Message.TextContent() != "partial" {
		t.Fatalf("error=%v attempts=%d result=%+v", err, fallback.Load(), res)
	}
}
