// Package openrouter is a minimal client for OpenRouter's chat completion and
// embedding endpoints.
package openrouter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

const (
	maxTokens   = 8000
	maxResponse = 16 << 20
	attempts    = 3
)

// retryDelay grows linearly with the attempt. A variable so tests can shorten it.
var retryDelay = time.Second

// Client calls OpenRouter.
type Client struct {
	BaseURL        string
	Key            string
	Model          string
	EmbeddingModel string
	HTTP           *http.Client
}

// Message is one chat message.
type Message struct {
	Role       string     `json:"role"` // system | user | assistant | tool
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	// ReasoningDetails must be sent back unchanged with the tool results, or
	// reasoning models reject the request.
	ReasoningDetails json.RawMessage `json:"reasoning_details,omitempty"`
}

// MarshalJSON sends null instead of empty content next to tool calls, because
// some providers reject empty text.
func (m Message) MarshalJSON() ([]byte, error) {
	type plain Message
	if m.Content != "" || len(m.ToolCalls) == 0 {
		return json.Marshal(plain(m))
	}
	return json.Marshal(struct {
		plain
		Content *string `json:"content"`
	}{plain: plain(m)})
}

// ToolCall is the model's request to run a tool.
type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"` // JSON, but not guaranteed to be valid
	} `json:"function"`
}

// Tool is a function offered to the model.
type Tool struct {
	Type     string   `json:"type"` // function
	Function Function `json:"function"`
}

// Function describes a Tool.
type Function struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parameters  any    `json:"parameters"` // JSON Schema
}

// Chat asks the model for the next message. With final set it must answer in
// text instead of calling another tool.
func (c *Client) Chat(ctx context.Context, messages []Message, tools []Tool, final bool) (Message, error) {
	body := map[string]any{
		"model":      c.Model,
		"messages":   messages,
		"max_tokens": maxTokens,
		// Customer data: only providers that do not store or train on prompts.
		"provider": map[string]string{"data_collection": "deny"},
	}
	if len(tools) > 0 {
		body["tools"] = tools
		if final {
			body["tool_choice"] = "none"
		}
	}
	var out struct {
		Choices []struct {
			Message Message `json:"message"`
		} `json:"choices"`
	}
	if err := c.post(ctx, "/chat/completions", body, &out); err != nil {
		return Message{}, err
	}
	if len(out.Choices) == 0 {
		return Message{}, errors.New("openrouter: no choices in response")
	}
	return out.Choices[0].Message, nil
}

// Embed returns the embedding of text.
func (c *Client) Embed(ctx context.Context, text string) ([]float32, error) {
	var out struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	body := map[string]any{
		"model": c.EmbeddingModel, "input": text,
		"provider": map[string]string{"data_collection": "deny"},
	}
	if err := c.post(ctx, "/embeddings", body, &out); err != nil {
		return nil, err
	}
	if len(out.Data) == 0 || len(out.Data[0].Embedding) == 0 {
		return nil, errors.New("openrouter: no embedding in response")
	}
	return out.Data[0].Embedding, nil
}

// apiError is an error reported by OpenRouter.
type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string { return fmt.Sprintf("openrouter: HTTP %d: %s", e.status, e.message) }

func (e *apiError) temporary() bool { return e.status == http.StatusTooManyRequests || e.status >= 500 }

func (c *Client) post(ctx context.Context, path string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	for try := 1; ; try++ {
		err := c.postOnce(ctx, path, data, out)
		var ae *apiError
		if err == nil || try == attempts || !errors.As(err, &ae) || !ae.temporary() {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(try) * retryDelay):
		}
	}
}

func (c *Client) postOnce(ctx context.Context, path string, data []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return err
	}
	// Provider failures can arrive as an error object with status 200.
	var failure struct {
		Error *struct {
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &failure)
	if failure.Error != nil {
		status := resp.StatusCode
		if code, ok := failure.Error.Code.(float64); ok && status == http.StatusOK {
			status = int(code)
		}
		return &apiError{status, failure.Error.Message}
	}
	if resp.StatusCode != http.StatusOK {
		return &apiError{resp.StatusCode, http.StatusText(resp.StatusCode)}
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("openrouter: decode response: %w", err)
	}
	return nil
}
