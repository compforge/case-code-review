package main

import (
	"context"
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	chat "github.com/qiankunli/case-code-review/internal/transcript"

	"github.com/qiankunli/case-code-review/internal/config/testconnection"
	"github.com/qiankunli/case-code-review/internal/llm"
)

func runLLM(args []string) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		printLLMUsage()
		return nil
	}

	switch args[0] {
	case "test":
		// Only the bare test command is allowed to contact the configured model.
		if len(args) == 2 && (args[1] == "--help" || args[1] == "-h") {
			fmt.Println("Usage: ccr llm test\n\nSend a short test conversation to the configured model. This uses the model API and may incur charges.")
			return nil
		}
		if len(args) != 1 {
			return fmt.Errorf("unexpected argument %q for 'ccr llm test'. Run 'ccr llm test --help' for usage", args[1])
		}
		return runLLMTest()
	case "providers":
		runLLMProviders()
		return nil
	default:
		return fmt.Errorf("unknown llm sub-command: %s\nRun 'ccr llm' for usage", args[0])
	}
}

func runLLMTest() error {
	cfgPath, err := resolveConfigPath()
	if err != nil {
		return err
	}

	appCfg, err := LoadAppConfig(cfgPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	ep, err := llm.ResolveEndpoint(cfgPath)
	if err != nil {
		return fmt.Errorf("resolve LLM endpoint: %w", err)
	}

	task, err := testconnection.LoadDefault()
	if err != nil {
		return fmt.Errorf("load test task config: %w", err)
	}
	var lang string
	if appCfg != nil {
		lang = appCfg.Language
	}
	task.ApplyLanguage(lang)

	timeout := 30 * time.Second
	if task.Timeout > 0 {
		timeout = time.Duration(task.Timeout) * time.Second
	}

	chatModel := llm.NewModel(ep)

	messages := make([]chat.Message, 0, len(task.Messages))
	for _, m := range task.Messages {
		messages = append(messages, chat.Message{Role: chat.Role(m.Role), Content: []chat.ContentBlock{chat.TextBlock(m.Content)}})
	}

	resp, err := func() (*chat.LLMResponse, error) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		return llm.Call(ctx, chatModel, chat.LLMRequest{Messages: messages, Config: &chat.CallConfig{MaxTokens: 2048}})
	}()
	if err != nil {
		return fmt.Errorf("llm request failed: %w", err)
	}

	model := ep.Model
	if llm.ResponseModel(resp) != "" {
		model = llm.ResponseModel(resp)
	}
	fmt.Printf("Source: %s\n", ep.Source)
	fmt.Printf("URL:    %s\n", ep.URL)
	fmt.Printf("Model:  %s\n", model)

	content := resp.Message.TextContent()
	if content == "" {
		content = "(empty response)"
	}
	fmt.Printf("%s\n", content)
	fmt.Println("✓ Connection test successful")
	return nil
}

func runLLMProviders() {
	providers := llm.ListProviders()
	fmt.Println("\nBuilt-in providers:")
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "  NAME\tPROTOCOL\tBASE URL\n")
	fmt.Fprintf(w, "  ----\t--------\t--------\n")
	for _, p := range providers {
		fmt.Fprintf(w, "  %s\t%s\t%s\n", p.Name, p.Protocol, p.BaseURL)
	}
	if err := w.Flush(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to flush output: %v\n", err)
	}
	fmt.Println("\nUse 'ccr config provider' to configure a provider interactively.")
	fmt.Println("Use 'ccr config set provider <name>' to switch providers non-interactively.")
}

func printLLMUsage() {
	fmt.Println(`LLM utility commands.

Usage:
  ccr llm <sub-command>

Sub-commands:
  test         Send a test conversation to the configured LLM model
  providers    List all built-in LLM providers

Examples:
  ccr llm test                   Verify LLM connectivity and configuration
  ccr llm providers              List available built-in providers`)
}
