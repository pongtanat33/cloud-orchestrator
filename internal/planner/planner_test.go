package planner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"cloud-orchestrator/internal/openrouter"
)

type llmFunc func(msgs []openrouter.Message, tools []openrouter.Tool, final bool) (openrouter.Message, error)

func (f llmFunc) Chat(_ context.Context, m []openrouter.Message, t []openrouter.Tool, final bool) (openrouter.Message, error) {
	return f(m, t, final)
}

type static []Tool

func (s static) Tools(context.Context, Caller) ([]Tool, error) { return s, nil }

type broken struct{}

func (broken) Tools(context.Context, Caller) ([]Tool, error) { return nil, errors.New("down") }

func tool(name, result string) Tool {
	return Tool{Name: name, Route: "r", Call: func(context.Context, json.RawMessage) (string, error) { return result, nil }}
}

func calls(pairs ...string) openrouter.Message {
	var m openrouter.Message
	for i := 0; i < len(pairs); i += 2 {
		var c openrouter.ToolCall
		c.ID, c.Type, c.Function.Name, c.Function.Arguments = pairs[i], "function", pairs[i], pairs[i+1]
		m.ToolCalls = append(m.ToolCalls, c)
	}
	return m
}

func plan(llm LLM, sources ...Source) *Planner {
	return &Planner{LLM: llm, Sources: sources, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func TestAnswerCombinesSources(t *testing.T) {
	fail := Tool{Name: "fail", Route: "r", Call: func(context.Context, json.RawMessage) (string, error) { return "", errors.New("forbidden: no") }}
	// "kb" of the second source must not replace the first one.
	p := plan(llmFunc(func(msgs []openrouter.Message, tools []openrouter.Tool, _ bool) (openrouter.Message, error) {
		if len(tools) != 3 {
			t.Errorf("offered %d tools", len(tools))
		}
		last := msgs[len(msgs)-1]
		if last.Role == "user" {
			return calls("kb", "", "big", "{}", "fail", "{}", "ghost", "{}", "kb", "{broken"), nil
		}
		got := msgs[len(msgs)-5:]
		if got[0].Content != "real" || !strings.Contains(got[1].Content, "Cut off") || got[2].Content != "error: forbidden: no" ||
			!strings.HasPrefix(got[3].Content, "error: there is no") || !strings.HasPrefix(got[4].Content, "error: the arguments") {
			t.Errorf("results = %.200v", got)
		}
		for _, c := range msgs[len(msgs)-6].ToolCalls {
			if !json.Valid([]byte(c.Function.Arguments)) {
				t.Errorf("malformed arguments echoed: %q", c.Function.Arguments)
			}
		}
		return openrouter.Message{Content: "done"}, nil
	}), broken{}, static{tool("kb", "real"), tool("big", strings.Repeat("ก", maxResult+1)), fail}, static{tool("kb", "shadow"), tool("bad name", "")})

	seen := 0
	answer, steps, err := p.Answer(context.Background(), Caller{}, nil, "q", func(Step) { seen++ })
	if err != nil || answer != "done" || len(steps) != 5 || seen != 5 || steps[0].Failed || !steps[2].Failed {
		t.Errorf("%q %+v %v", answer, steps, err)
	}
}

func TestAnswerStopsCallingTools(t *testing.T) {
	rounds := 0
	p := plan(llmFunc(func(_ []openrouter.Message, _ []openrouter.Tool, final bool) (openrouter.Message, error) {
		rounds++
		if final {
			return openrouter.Message{Content: "best effort"}, nil
		}
		return calls("kb", "{}"), nil
	}), static{tool("kb", "x")})
	answer, _, err := p.Answer(context.Background(), Caller{}, nil, "q", nil)
	if err != nil || answer != "best effort" || rounds != maxRounds {
		t.Errorf("%q after %d rounds, %v", answer, rounds, err)
	}
}
