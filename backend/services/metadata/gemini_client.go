package metadata

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"novastream/internal/aiprovider"
	"novastream/internal/apiusage"
)

const geminiBaseURL = "https://generativelanguage.googleapis.com/v1beta"

const (
	aiProviderOllama     = "ollama"
	aiProviderGemini     = "gemini"
	aiProviderOpenAI     = "openai"
	aiProviderAnthropic  = "anthropic"
	aiProviderOpenRouter = "openrouter"
	aiProviderNanoGPT    = "nanogpt"
	aiProviderLinkAPI    = "linkapi"
)

type AIConfig struct {
	Provider string
	APIKey   string
	Model    string
	BaseURL  string
}

type geminiClient struct {
	provider    string
	apiKey      string
	model       string
	baseURL     string
	httpc       *http.Client
	cache       *fileCache
	throttleMu  sync.Mutex
	lastRequest time.Time
	minInterval time.Duration
	// Shared across language-scoped Service copies so duplicate in-flight
	// recommendation requests hit the provider once.
	inflight sync.Map
}

func newAIClient(cfg AIConfig, httpc *http.Client, cache *fileCache) *geminiClient {
	provider := normalizeMetadataAIProvider(cfg.Provider, cfg.APIKey)
	if httpc == nil {
		timeout := 30 * time.Second
		if provider == aiProviderOllama {
			timeout = aiprovider.OllamaTimeout
		}
		httpc = &http.Client{Timeout: timeout}
	}
	httpc = apiusage.TrackClient(httpc, metadataAIProviderLabel(provider), "Metadata AI")
	return &geminiClient{
		provider:    provider,
		apiKey:      strings.TrimSpace(cfg.APIKey),
		model:       strings.TrimSpace(cfg.Model),
		baseURL:     strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		httpc:       httpc,
		cache:       cache,
		minInterval: 100 * time.Millisecond,
	}
}

func metadataAIProviderLabel(provider string) string {
	switch provider {
	case aiProviderOllama:
		return "Ollama"
	case aiProviderGemini:
		return "Gemini"
	case aiProviderOpenAI:
		return "OpenAI"
	case aiProviderAnthropic:
		return "Anthropic"
	case aiProviderOpenRouter:
		return "OpenRouter"
	case aiProviderNanoGPT:
		return "NanoGPT"
	case aiProviderLinkAPI:
		return "LinkAPI"
	default:
		return "Metadata AI"
	}
}

func (c *geminiClient) isConfigured() bool {
	if c == nil || c.provider == "" {
		return false
	}
	if c.provider == aiProviderOllama {
		return c.model != ""
	}
	return c.apiKey != ""
}

func normalizeMetadataAIProvider(provider, apiKey string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "none":
		if strings.TrimSpace(apiKey) == "" {
			return ""
		}
		return aiProviderGemini
	case "ollama":
		return aiProviderOllama
	case "gemini", "google", "google-gemini":
		return aiProviderGemini
	case "openai", "chatgpt", "gpt":
		return aiProviderOpenAI
	case "anthropic", "claude":
		return aiProviderAnthropic
	case "openrouter", "open-router":
		return aiProviderOpenRouter
	case "nanogpt", "nano-gpt", "nano_gpt":
		return aiProviderNanoGPT
	case "linkapi", "link-api", "link_api":
		return aiProviderLinkAPI
	default:
		return strings.ToLower(strings.TrimSpace(provider))
	}
}

func (c *geminiClient) providerLabel() string {
	switch c.provider {
	case aiProviderOllama:
		return "Ollama"
	case aiProviderOpenAI:
		return "OpenAI"
	case aiProviderAnthropic:
		return "Anthropic"
	case aiProviderOpenRouter:
		return "OpenRouter"
	case aiProviderNanoGPT:
		return "NanoGPT"
	case aiProviderLinkAPI:
		return "LinkAPI"
	default:
		return "Gemini"
	}
}

func (c *geminiClient) defaultModel() string {
	switch c.provider {
	case aiProviderOllama:
		return ""
	case aiProviderOpenAI:
		// OpenAI's small tier (replacement for gpt-4o-mini): short JSON needs no
		// flagship, and gpt-5.5 costs about 50x as much.
		return "gpt-6-luna"
	case aiProviderAnthropic:
		// Anthropic's small, fast tier: recommendations need short JSON, not
		// a flagship. claude-sonnet-4-5 was retired on 2026-11-30.
		return "claude-haiku-5-5"
	case aiProviderOpenRouter:
		// OpenRouter's moving alias for OpenAI's small tier.
		// ~openai/gpt-latest became ~openai/gpt-sol-latest, a flagship at
		// about 20x the price.
		return "~openai/gpt-luna-latest"
	case aiProviderNanoGPT:
		// OpenAI's named replacement for gpt-4o-mini, which shuts down on
		// 2027-01-14; NanoGPT lists OpenAI models with a vendor prefix.
		return "openai/gpt-6-luna"
	case aiProviderLinkAPI:
		// Same replacement; LinkAPI takes OpenAI's own model IDs.
		return "gpt-6-luna"
	default:
		return "gemma-4-26b-a4b-it"
	}
}

func (c *geminiClient) modelName() string {
	if strings.TrimSpace(c.model) != "" {
		return strings.TrimSpace(c.model)
	}
	return c.defaultModel()
}

func (c *geminiClient) defaultBaseURL() string {
	switch c.provider {
	case aiProviderOpenAI:
		return "https://api.openai.com/v1"
	case aiProviderAnthropic:
		return "https://api.anthropic.com/v1"
	case aiProviderOpenRouter:
		return "https://openrouter.ai/api/v1"
	case aiProviderNanoGPT:
		return "https://nano-gpt.com/api/v1"
	case aiProviderLinkAPI:
		return "https://api.linkapi.org/v1"
	default:
		return geminiBaseURL
	}
}

func (c *geminiClient) resolvedBaseURL() string {
	if c.provider == aiProviderOllama {
		base, _ := aiprovider.OllamaBaseURL(c.baseURL)
		return base
	}
	if c.baseURL != "" {
		return c.baseURL
	}
	return c.defaultBaseURL()
}

const aiSingleflightTimeout = 90 * time.Second

func (c *geminiClient) inferenceTimeout() time.Duration {
	if c.provider == aiProviderOllama {
		return aiprovider.OllamaTimeout
	}
	return aiSingleflightTimeout
}

func (c *geminiClient) cacheModelKey() string {
	return fmt.Sprintf("%s-%x", c.modelName(), sha256.Sum256([]byte(c.resolvedBaseURL())))
}

func (c *geminiClient) singleflight(ctx context.Context, key string, fetch func(context.Context) (any, error)) (any, error) {
	if c == nil {
		return nil, errors.New("AI provider not configured")
	}
	call := &cachedFetchInflightResult{done: make(chan struct{})}
	actual, loaded := c.inflight.LoadOrStore(key, call)
	if loaded {
		inflight := actual.(*cachedFetchInflightResult)
		select {
		case <-inflight.done:
			return inflight.value, inflight.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	defer func() {
		c.inflight.Delete(key)
		close(call.done)
	}()

	// Detach from the caller so an aborted duplicate request cannot cancel
	// the shared provider call that other waiters still need.
	fetchCtx, cancel := context.WithTimeout(context.Background(), c.inferenceTimeout())
	defer cancel()
	value, err := fetch(fetchCtx)
	call.value = value
	call.err = err
	return value, err
}

// geminiRequest is the request body for the Gemini generateContent API.
type geminiRequest struct {
	SystemInstruction *geminiContent          `json:"systemInstruction,omitempty"`
	Contents          []geminiContent         `json:"contents"`
	GenerationConfig  *geminiGenerationConfig `json:"generationConfig,omitempty"`
}

type geminiContent struct {
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	Text string `json:"text"`
}

// noThinkSystem is the system instruction that suppresses Gemma 4 thinking tokens.
var noThinkSystem = &geminiContent{Parts: []geminiPart{{Text: "You are a helpful assistant. no thought tokens. Respond directly without reasoning."}}}

// noThinkPrompt wraps a prompt with the <thought off> prefix that, combined with
// noThinkSystem, reliably suppresses the Gemma 4 thinking chain (~14s vs ~36s).
func noThinkPrompt(prompt string) string {
	return "<thought off> " + prompt
}

type geminiGenerationConfig struct {
	Temperature      float64 `json:"temperature"`
	MaxOutputTokens  int     `json:"maxOutputTokens"`
	ResponseMIMEType string  `json:"responseMimeType,omitempty"`
}

// geminiResponse is the response from the Gemini generateContent API.
type geminiResponse struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text    string `json:"text"`
				Thought bool   `json:"thought"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
	Error *struct {
		Message string `json:"message"`
		Code    int    `json:"code"`
	} `json:"error,omitempty"`
}

// geminiResponseText returns the first non-thought part text from a response.
// Gemma 4 thinking models split output into a thought part (reasoning chain)
// and an answer part — we always want the answer.
func geminiResponseText(resp geminiResponse) (string, error) {
	if len(resp.Candidates) == 0 {
		return "", errors.New("gemini returned empty response")
	}
	parts := resp.Candidates[0].Content.Parts
	for _, p := range parts {
		if !p.Thought {
			return p.Text, nil
		}
	}
	if len(parts) > 0 {
		return parts[len(parts)-1].Text, nil
	}
	return "", errors.New("gemini returned empty response")
}

type openAIChatRequest struct {
	Model               string              `json:"model"`
	Messages            []openAIChatMessage `json:"messages"`
	Temperature         float64             `json:"temperature,omitempty"`
	MaxTokens           int                 `json:"max_tokens,omitempty"`
	MaxCompletionTokens int                 `json:"max_completion_tokens,omitempty"`
	ReasoningEffort     string              `json:"reasoning_effort,omitempty"`
	Stream              bool                `json:"stream"`
}

// outputTokenFloor is the smallest output budget sent to any model. Models
// that think before answering (OpenAI reasoning models, Claude, Gemini 2.5+,
// DeepSeek R1, Qwen 3, gpt-oss, also behind aggregators and Ollama) count
// their reasoning against the limit, so the 256-token surprise budget could
// be spent before any JSON is written. Only tokens actually generated are
// billed, and models that don't think stop after the short answer anyway.
const outputTokenFloor = 4096

// isOpenAIReasoningModel reports whether model is an OpenAI reasoning model
// (o-series, GPT-5 and later). They reject a non-default temperature, count
// reasoning tokens against the output limit and accept reasoning_effort.
// Vendor prefixes used by aggregators ("openai/gpt-6-luna") and OpenRouter's
// moving GPT aliases ("~openai/gpt-luna-latest") are recognised too; the
// "-chat" variants are not reasoning models.
func isOpenAIReasoningModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	if strings.Contains(m, "chat") {
		return false
	}
	if strings.HasPrefix(m, "gpt-") && strings.HasSuffix(m, "-latest") {
		return true
	}
	for _, prefix := range []string{"o1", "o3", "o4", "gpt-5", "gpt-6", "gpt-7"} {
		if strings.HasPrefix(m, prefix) {
			return true
		}
	}
	return false
}

// isOpenAIChatLatestModel reports whether model is one of OpenAI's chat
// snapshots that accept neither a temperature nor a reasoning effort:
// "chat-latest" and GPT-5.1 or later "-chat" variants (gpt-5-chat-latest,
// which took a temperature, is shut down).
func isOpenAIChatLatestModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	if m == "chat-latest" || strings.HasSuffix(m, "-chat-latest") {
		return true
	}
	if !strings.Contains(m, "-chat") {
		return false
	}
	for _, prefix := range []string{"gpt-5.", "gpt-6", "gpt-7"} {
		if strings.HasPrefix(m, prefix) {
			return true
		}
	}
	return false
}

// isOfficialOpenAIHost reports whether requests go to OpenAI's own API.
func (c *geminiClient) isOfficialOpenAIHost() bool {
	u, err := url.Parse(c.resolvedBaseURL())
	return err == nil && strings.EqualFold(u.Hostname(), "api.openai.com")
}

// anthropicThinkingControl returns the thinking and effort settings that keep
// a Claude model's reasoning short for a small JSON answer, per Anthropic's
// model table: Haiku 5.x accepts thinking "disabled" at its default effort;
// Claude 5.x, Opus 4.5-4.8 and Sonnet 4.6 take effort "low" (Sonnet 5.5, Opus
// 5.5, Fable and Mythos reject "disabled"); older models (Sonnet/Haiku 4.5
// and earlier) don't think by default and reject effort, so they get neither.
func anthropicThinkingControl(model string) (*anthropicThinking, *anthropicOutputConfig) {
	m := strings.ToLower(strings.TrimSpace(model))
	if strings.HasPrefix(m, "claude-haiku-5") {
		return &anthropicThinking{Type: "disabled"}, nil
	}
	for _, prefix := range []string{"claude-sonnet-5", "claude-opus-5", "claude-fable-", "claude-mythos-",
		"claude-opus-4-5", "claude-opus-4-6", "claude-opus-4-7", "claude-opus-4-8", "claude-sonnet-4-6"} {
		if strings.HasPrefix(m, prefix) {
			return nil, &anthropicOutputConfig{Effort: "low"}
		}
	}
	return nil, nil
}

type openAIChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type openAIChatResponse struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error,omitempty"`
}

type anthropicRequest struct {
	Model        string                 `json:"model"`
	MaxTokens    int                    `json:"max_tokens"`
	Thinking     *anthropicThinking     `json:"thinking,omitempty"`
	OutputConfig *anthropicOutputConfig `json:"output_config,omitempty"`
	System       string                 `json:"system,omitempty"`
	Messages     []anthropicMessage     `json:"messages"`
}

type anthropicThinking struct {
	Type string `json:"type"`
}

type anthropicOutputConfig struct {
	Effort string `json:"effort,omitempty"`
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type anthropicResponse struct {
	StopReason string `json:"stop_reason"`
	Content    []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error,omitempty"`
}
