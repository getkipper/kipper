package ai

import (
	"context"
	"fmt"
)

// Message represents a conversation message with a "user" or "assistant" role.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// StreamChunk carries response text, a completion signal, or a stream read error.
// Content can include provider notices about truncation or a declined request.
type StreamChunk struct {
	Content string
	Done    bool
	Err     error
}

// Provider abstracts an AI model API that supports streaming chat.
type Provider interface {
	// Chat sends the system prompt and conversation to the provider and streams
	// response chunks in order. Request failures return a nil channel and an error.
	// Stream read errors arrive in StreamChunk.Err. Done marks a provider completion
	// signal, but the channel can close without one if the response ends early.
	// Callers must drain the channel so the streaming goroutine can release resources.
	Chat(ctx context.Context, system string, messages []Message) (<-chan StreamChunk, error)
}

// Config holds the settings needed to create a provider.
type Config struct {
	Provider  string
	APIKey    string
	Model     string
	OllamaURL string
}

// NewProvider creates a Claude, OpenAI, or Ollama provider without making a request.
// An empty Model selects claude-sonnet-5-5, gpt-4o, or llama3.1, respectively.
// An empty OllamaURL defaults to http://localhost:11434.
// An unknown or empty Provider returns nil and an error.
func NewProvider(cfg Config) (Provider, error) {
	switch cfg.Provider {
	case "claude":
		model := cfg.Model
		if model == "" {
			model = "claude-sonnet-5-5"
		}
		return &Claude{APIKey: cfg.APIKey, Model: model}, nil

	case "openai":
		model := cfg.Model
		if model == "" {
			model = "gpt-4o"
		}
		return &OpenAI{APIKey: cfg.APIKey, Model: model}, nil

	case "ollama":
		url := cfg.OllamaURL
		if url == "" {
			url = "http://localhost:11434"
		}
		model := cfg.Model
		if model == "" {
			model = "llama3.1"
		}
		return &Ollama{URL: url, Model: model}, nil

	default:
		return nil, fmt.Errorf("unknown AI provider: %q", cfg.Provider)
	}
}
