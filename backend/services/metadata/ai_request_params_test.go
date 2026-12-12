package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestAIClientDefaultModels(t *testing.T) {
	want := map[string]string{
		aiProviderGemini:     "gemma-4-26b-a4b-it",
		aiProviderOpenAI:     "gpt-6-luna",
		aiProviderAnthropic:  "claude-haiku-5-5",
		aiProviderOpenRouter: "~openai/gpt-luna-latest",
		aiProviderNanoGPT:    "openai/gpt-6-luna",
		aiProviderLinkAPI:    "gpt-6-luna",
		aiProviderOllama:     "",
	}
	for provider, model := range want {
		c := &geminiClient{provider: provider}
		if got := c.modelName(); got != model {
			t.Errorf("%s default model = %q, want %q", provider, got, model)
		}
	}
	c := &geminiClient{provider: aiProviderAnthropic, model: " claude-opus-5-5 "}
	if got := c.modelName(); got != "claude-opus-5-5" {
		t.Errorf("configured model = %q, want it to override the default", got)
	}
}

func TestIsOpenAIReasoningModel(t *testing.T) {
	for model, want := range map[string]bool{
		"gpt-5.5":                 true,
		"gpt-6-luna":              true,
		"openai/gpt-6-luna":       true,
		"~openai/gpt-luna-latest": true,
		"~openai/gpt-sol-latest":  true,
		"openai/gpt-5.2-chat":     false,
		"o3-mini":                 true,
		"o4-mini":                 true,
		"gpt-4o-mini":             false,
		"openai/gpt-4o-mini":      false,
		"gpt-4.1":                 false,
		"llama3.2":                false,
		"gemma-4-26b-a4b-it":      false,
		"gpt-oss:20b":             false,
		"":                        false,
	} {
		if got := isOpenAIReasoningModel(model); got != want {
			t.Errorf("isOpenAIReasoningModel(%q) = %v, want %v", model, got, want)
		}
	}
}

// captureAIRequest runs one completion of the surprise call's shape
// (temperature 1.5, 256 tokens) against a fake provider and returns the
// decoded request body.
func captureAIRequest(t *testing.T, provider, model, response string) map[string]any {
	t.Helper()
	return captureAIRequestAt(t, provider, model, response, "custom")
}

// captureAIRequestAt is captureAIRequest with a choice of base URL: "custom"
// points the client at the fake server, "" keeps the provider's default
// URL and reroutes the connection to the fake server.
func captureAIRequestAt(t *testing.T, provider, model, response, baseURL string) map[string]any {
	t.Helper()
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(response))
	}))
	defer server.Close()

	cfg := AIConfig{Provider: provider, APIKey: "k", Model: model}
	httpc := server.Client()
	if baseURL == "custom" {
		cfg.BaseURL = server.URL
	} else {
		target, _ := url.Parse(server.URL)
		httpc = &http.Client{Transport: rerouteTransport{target: target}}
	}
	c := newAIClient(cfg, httpc, nil)
	var err error
	switch provider {
	case aiProviderAnthropic:
		_, err = c.completeAnthropic(context.Background(), "p", 1.5, 256, "test")
	case aiProviderGemini:
		_, err = c.completeGemini(context.Background(), "p", 1.5, 256, "test")
	default:
		_, err = c.completeOpenAICompatible(context.Background(), "p", 1.5, 256, "test")
	}
	if err != nil {
		t.Fatalf("%s/%s completion: %v", provider, model, err)
	}
	return body
}

const openAIOK = `{"choices":[{"message":{"content":"[]"}}]}`

func TestOpenAIReasoningModelRequestParams(t *testing.T) {
	body := captureAIRequest(t, aiProviderOpenAI, "", openAIOK)
	if body["model"] != "gpt-6-luna" {
		t.Fatalf("model = %v", body["model"])
	}
	if _, ok := body["temperature"]; ok {
		t.Errorf("temperature sent to a reasoning model: %v", body["temperature"])
	}
	if _, ok := body["max_tokens"]; ok {
		t.Errorf("max_tokens sent to OpenAI: %v", body["max_tokens"])
	}
	if body["max_completion_tokens"] != float64(outputTokenFloor) {
		t.Errorf("max_completion_tokens = %v, want %d", body["max_completion_tokens"], outputTokenFloor)
	}
	if body["reasoning_effort"] != "low" {
		t.Errorf("reasoning_effort = %v, want low", body["reasoning_effort"])
	}
}

func TestOpenAINonReasoningModelKeepsTemperature(t *testing.T) {
	body := captureAIRequestAt(t, aiProviderOpenAI, "gpt-4.1", openAIOK, "")
	if body["temperature"] != 1.5 {
		t.Errorf("temperature = %v, want 1.5", body["temperature"])
	}
	if body["max_completion_tokens"] != float64(outputTokenFloor) {
		t.Errorf("max_completion_tokens = %v, want %d", body["max_completion_tokens"], outputTokenFloor)
	}
	if _, ok := body["reasoning_effort"]; ok {
		t.Errorf("reasoning_effort sent to a non-reasoning model")
	}
	if _, ok := body["max_tokens"]; ok {
		t.Errorf("max_tokens sent to OpenAI")
	}
}

// The OpenAI provider with a custom base URL reaches any OpenAI-compatible
// server; some (Mistral) reject unknown fields, so a non-reasoning model gets
// max_tokens there.
func TestOpenAICustomBaseURLKeepsMaxTokens(t *testing.T) {
	body := captureAIRequest(t, aiProviderOpenAI, "mistral-small-latest", openAIOK)
	if body["max_tokens"] != float64(outputTokenFloor) {
		t.Errorf("max_tokens = %v, want %d", body["max_tokens"], outputTokenFloor)
	}
	if _, ok := body["max_completion_tokens"]; ok {
		t.Errorf("max_completion_tokens sent to a custom OpenAI-compatible server")
	}
	if body["temperature"] != 1.5 {
		t.Errorf("temperature = %v, want 1.5", body["temperature"])
	}
}

func TestAggregatorsKeepMaxTokens(t *testing.T) {
	body := captureAIRequest(t, aiProviderNanoGPT, "", openAIOK)
	if body["model"] != "openai/gpt-6-luna" {
		t.Fatalf("model = %v", body["model"])
	}
	if body["max_tokens"] != float64(outputTokenFloor) {
		t.Errorf("max_tokens = %v, want %d", body["max_tokens"], outputTokenFloor)
	}
	if _, ok := body["max_completion_tokens"]; ok {
		t.Errorf("max_completion_tokens sent to an aggregator")
	}
	if _, ok := body["temperature"]; ok {
		t.Errorf("temperature sent to a reasoning model")
	}

	body = captureAIRequest(t, aiProviderOllama, "llama3.2", openAIOK)
	if body["max_tokens"] != float64(outputTokenFloor) || body["temperature"] != 1.5 {
		t.Errorf("ollama request = %v, want max_tokens %d and temperature 1.5", body, outputTokenFloor)
	}
}

const anthropicOK = `{"stop_reason":"end_turn","content":[{"type":"text","text":"[]"}]}`

func TestAnthropicRequestParams(t *testing.T) {
	body := captureAIRequest(t, aiProviderAnthropic, "", anthropicOK)
	if body["model"] != "claude-haiku-5-5" {
		t.Fatalf("model = %v", body["model"])
	}
	if _, ok := body["temperature"]; ok {
		t.Errorf("temperature sent to Anthropic: %v", body["temperature"])
	}
	if body["max_tokens"] != float64(outputTokenFloor) {
		t.Errorf("max_tokens = %v, want %d", body["max_tokens"], outputTokenFloor)
	}
	thinking, _ := body["thinking"].(map[string]any)
	if thinking["type"] != "disabled" {
		t.Errorf("thinking = %v, want disabled for Haiku 5.5", body["thinking"])
	}
}

func TestAnthropicTruncatedResponseIsAnError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"stop_reason":"max_tokens","content":[{"type":"text","text":"[{\"title\":"}]}`))
	}))
	defer server.Close()
	c := newAIClient(AIConfig{Provider: aiProviderAnthropic, APIKey: "k", BaseURL: server.URL}, server.Client(), nil)
	_, err := c.completeAnthropic(context.Background(), "p", 1.5, 256, "test")
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("err = %v, want a truncation error", err)
	}
}

func TestGeminiRequestParams(t *testing.T) {
	body := captureAIRequest(t, aiProviderGemini, "", `{"candidates":[{"content":{"parts":[{"text":"[]"}]}}]}`)
	cfg, _ := body["generationConfig"].(map[string]any)
	if cfg["temperature"] != 1.5 || cfg["maxOutputTokens"] != float64(outputTokenFloor) {
		t.Errorf("generationConfig = %v, want temperature 1.5 and maxOutputTokens %d", cfg, outputTokenFloor)
	}
	if body["systemInstruction"] == nil {
		t.Errorf("Gemma no-thinking system instruction missing")
	}
}

func TestAnthropicThinkingControlPerModel(t *testing.T) {
	for model, want := range map[string]string{
		"claude-haiku-5-5":  "thinking=disabled",
		"claude-sonnet-5-5": "effort=low",
		"claude-opus-5-5":   "effort=low",
		"claude-fable-5-2":  "effort=low",
		"claude-opus-4-8":   "effort=low",
		"claude-sonnet-4-6": "effort=low",
		"claude-haiku-4-5":  "",
		"claude-sonnet-4-5": "",
	} {
		body := captureAIRequest(t, aiProviderAnthropic, model, anthropicOK)
		got := ""
		if th, ok := body["thinking"].(map[string]any); ok {
			got = "thinking=" + th["type"].(string)
		}
		if oc, ok := body["output_config"].(map[string]any); ok {
			got += "effort=" + oc["effort"].(string)
		}
		if got != want {
			t.Errorf("%s: %q, want %q", model, got, want)
		}
		if _, ok := body["temperature"]; ok {
			t.Errorf("%s: temperature sent", model)
		}
	}
}

func TestOpenRouterDefaultAliasIsTreatedAsReasoning(t *testing.T) {
	body := captureAIRequest(t, aiProviderOpenRouter, "", openAIOK)
	if body["model"] != "~openai/gpt-luna-latest" || body["reasoning_effort"] != "low" || body["max_tokens"] != float64(outputTokenFloor) {
		t.Errorf("openrouter request = %v", body)
	}
	if _, ok := body["temperature"]; ok {
		t.Errorf("temperature sent to a reasoning alias")
	}
}

// rerouteTransport sends every request to target, keeping the path, so a
// client can use a provider's real base URL against a fake server.
type rerouteTransport struct{ target *url.URL }

func (rt rerouteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = rt.target.Scheme, rt.target.Host
	return http.DefaultTransport.RoundTrip(r)
}

func TestIsOfficialOpenAIHost(t *testing.T) {
	for _, tc := range []struct {
		provider, baseURL string
		want              bool
	}{
		{aiProviderOpenAI, "", true},
		{aiProviderOpenAI, "https://API.openai.com/v1", true},
		{aiProviderOpenAI, "https://api.mistral.ai/v1", false},
		{aiProviderLinkAPI, "", false},
		{aiProviderNanoGPT, "", false},
	} {
		c := &geminiClient{provider: tc.provider, baseURL: tc.baseURL}
		if got := c.isOfficialOpenAIHost(); got != tc.want {
			t.Errorf("%s %q: %v, want %v", tc.provider, tc.baseURL, got, tc.want)
		}
	}
}

func TestOpenAIReasoningModelBehindRelayGetsMaxCompletionTokens(t *testing.T) {
	for _, provider := range []string{aiProviderOpenAI, aiProviderLinkAPI} {
		body := captureAIRequest(t, provider, "gpt-6-luna", openAIOK)
		if body["max_completion_tokens"] != float64(outputTokenFloor) {
			t.Errorf("%s: max_completion_tokens = %v, want %d", provider, body["max_completion_tokens"], outputTokenFloor)
		}
		if _, ok := body["max_tokens"]; ok {
			t.Errorf("%s: max_tokens sent with a reasoning model", provider)
		}
	}
}

func TestOpenAIChatLatestSendsNeitherTemperatureNorEffort(t *testing.T) {
	for model, want := range map[string]bool{
		"chat-latest":            true,
		"gpt-5.1-chat-latest":    true,
		"openai/gpt-chat-latest": true,
		"gpt-5.2-chat":           true,
		"gpt-6-luna":             false,
		"gpt-4.1":                false,
	} {
		if got := isOpenAIChatLatestModel(model); got != want {
			t.Errorf("isOpenAIChatLatestModel(%q) = %v, want %v", model, got, want)
		}
	}
	body := captureAIRequestAt(t, aiProviderOpenAI, "chat-latest", openAIOK, "")
	if _, ok := body["temperature"]; ok {
		t.Errorf("temperature sent to chat-latest")
	}
	if _, ok := body["reasoning_effort"]; ok {
		t.Errorf("reasoning_effort sent to chat-latest")
	}
	if body["max_completion_tokens"] != float64(outputTokenFloor) {
		t.Errorf("max_completion_tokens = %v", body["max_completion_tokens"])
	}
}

func TestAnthropicRefusalIsAnError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"stop_reason":"refusal","content":[{"type":"text","text":"[{"}]}`))
	}))
	defer server.Close()
	c := newAIClient(AIConfig{Provider: aiProviderAnthropic, APIKey: "k", BaseURL: server.URL}, server.Client(), nil)
	_, err := c.completeAnthropic(context.Background(), "p", 1.5, 256, "test")
	if err == nil || !strings.Contains(err.Error(), "declined") {
		t.Fatalf("err = %v, want a refusal error", err)
	}
}
