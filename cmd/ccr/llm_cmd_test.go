package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// +case:id=llm_help_offline,desc=`help or an invalid argument follows llm test`,expect=`no provider request is dispatched`
func TestLLMTestHelpStaysOffline(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected provider call", http.StatusBadRequest)
	}))
	defer server.Close()
	t.Setenv("CCR_LLM_URL", server.URL)
	t.Setenv("CCR_LLM_TOKEN", "fixture")
	t.Setenv("CCR_LLM_MODEL", "test")
	for _, args := range [][]string{{"--help"}, {"-h"}, {"test", "--help"}, {"test", "-h"}} {
		if err := runLLM(args); err != nil {
			t.Errorf("llm %v: %v", args, err)
		}
	}
	for _, args := range [][]string{{"test", "--unknown"}, {"test", "--help", "extra"}} {
		if err := runLLM(args); err == nil {
			t.Errorf("llm %v accepted unexpected argument", args)
		}
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("sent %d requests", got)
	}
}
