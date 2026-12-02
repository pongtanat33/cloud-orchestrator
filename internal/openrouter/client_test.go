package openrouter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestChat(t *testing.T) {
	retryDelay = time.Millisecond
	var bodies []string
	replies := []string{
		`{"error":{"code":502,"message":"provider down"}}`, // status 200, retried
		`{"choices":[{"message":{"role":"assistant","content":null,"reasoning_details":[{"type":"x","signature":"s"}],
		  "tool_calls":[{"id":"1","type":"function","function":{"name":"f","arguments":"{}"}}]}}]}`,
		`{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`,
		`{"error":{"code":402,"message":"no credits"}}`, // not retried
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer key" {
			t.Errorf("request %s %v", r.URL, r.Header)
		}
		_, _ = io.WriteString(w, replies[len(bodies)])
		bodies = append(bodies, string(b))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Key: "key", Model: "m", HTTP: srv.Client()}
	tools := []Tool{{Type: "function", Function: Function{Name: "f", Parameters: map[string]any{"type": "object"}}}}

	m, err := c.Chat(context.Background(), []Message{{Role: "user", Content: "q"}}, tools, false)
	if err != nil || len(m.ToolCalls) != 1 || len(bodies) != 2 {
		t.Fatalf("%+v %v after %d requests", m, err, len(bodies))
	}
	if _, err := c.Chat(context.Background(), []Message{m, {Role: "tool", ToolCallID: "1", Content: "r"}}, tools, true); err != nil {
		t.Fatal(err)
	}
	var sent struct {
		Messages   []map[string]any  `json:"messages"`
		ToolChoice string            `json:"tool_choice"`
		Provider   map[string]string `json:"provider"`
	}
	_ = json.Unmarshal([]byte(bodies[2]), &sent)
	content, present := sent.Messages[0]["content"]
	if !present || content != nil || sent.Messages[0]["reasoning_details"] == nil || sent.Messages[1]["content"] != "r" ||
		sent.ToolChoice != "none" || sent.Provider["data_collection"] != "deny" {
		t.Errorf("sent %s", bodies[2])
	}
	if _, err := c.Chat(context.Background(), nil, nil, false); err == nil || !strings.Contains(err.Error(), "no credits") || len(bodies) != 4 {
		t.Errorf("%v after %d requests", err, len(bodies))
	}
}
