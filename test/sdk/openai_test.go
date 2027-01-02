// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package sdk

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/option"
	"github.com/openai/openai-go/v4/responses"
)

func openaiClient(url, key string) openai.Client {
	// v4 sends a key over plain HTTP only with this option, meant for loopback.
	return openai.NewClient(option.WithBaseURL(url+"/v1"), option.WithAPIKey(key), option.WithMaxRetries(0),
		option.WithUnsafeAllowHTTP())
}

var weatherSchema = map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}}

func chat(model, prompt string) openai.ChatCompletionNewParams {
	return openai.ChatCompletionNewParams{
		Model:    model,
		Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage(prompt)},
		Tools: []openai.ChatCompletionToolUnionParam{
			openai.ChatCompletionFunctionTool(openai.FunctionDefinitionParam{Name: "weather", Parameters: weatherSchema})},
	}
}

func respond(prompt string) responses.ResponseNewParams {
	return responses.ResponseNewParams{
		Model: model,
		Input: responses.ResponseNewParamsInputUnion{OfString: openai.String(prompt)},
		Tools: []responses.ToolUnionParam{responses.ToolParamOfFunction("weather", weatherSchema, false)},
	}
}

// streamChat reads a chat stream to its end.
func streamChat(url, prompt string) (openai.ChatCompletion, error) {
	c := openaiClient(url, nodeKey)
	s := c.Chat.Completions.NewStreaming(context.Background(), chat(model, prompt))
	defer s.Close()
	var acc openai.ChatCompletionAccumulator
	for s.Next() {
		if !acc.AddChunk(s.Current()) {
			return acc.ChatCompletion, errors.New("the SDK could not accumulate a chunk")
		}
	}
	return acc.ChatCompletion, s.Err()
}

func checkChat(t *testing.T, got openai.ChatCompletion, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Choices) != 1 || len(got.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("want one choice with one tool call: %+v", got.Choices)
	}
	c := got.Choices[0]
	call := c.Message.ToolCalls[0]
	if c.Message.Content != "Checking." || c.FinishReason != "tool_calls" || call.ID != "call_1" ||
		call.Function.Name != "weather" || call.Function.Arguments != `{"city":"Oslo"}` {
		t.Fatalf("content %q, finish %q, call %q %s(%s)", c.Message.Content, c.FinishReason, call.ID, call.Function.Name, call.Function.Arguments)
	}
}

func TestOpenAIChat(t *testing.T) {
	up(t, func(t *testing.T, url string) {
		c := openaiClient(url, nodeKey)
		got, err := c.Chat.Completions.New(context.Background(), chat(model, "hi"))
		if err != nil {
			t.Fatal(err)
		}
		checkChat(t, *got, nil)
	})
}

func TestOpenAIChatStream(t *testing.T) {
	up(t, func(t *testing.T, url string) {
		got, err := streamChat(url, "hi")
		checkChat(t, got, err)
	})
	// The stream opens with the gateway's comment, which the SDK must skip.
	t.Run("fallback", func(t *testing.T) {
		got, err := streamChat(behindFallback(t), "hi")
		checkChat(t, got, err)
	})
}

func TestOpenAIResponses(t *testing.T) {
	up(t, func(t *testing.T, url string) {
		c := openaiClient(url, nodeKey)
		// The stream goes first: it is the request that starts a cold engine.
		s := c.Responses.NewStreaming(context.Background(), respond("hi"))
		defer s.Close()
		args, done := "", false
		for s.Next() {
			switch ev := s.Current(); ev.Type {
			case "response.function_call_arguments.delta":
				args += ev.Delta
			case "response.completed":
				done = true
			}
		}
		if s.Err() != nil || args != `{"city":"Oslo"}` || !done {
			t.Errorf("stream: arguments %s, completed %v, err %v", args, done, s.Err())
		}
		got, err := c.Responses.New(context.Background(), respond("hi"))
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Output) != 1 || got.Output[0].Name != "weather" || got.Output[0].CallID != "call_1" {
			t.Errorf("output %+v", got.Output)
		}
	})
}

func TestOpenAIModelsAndEmbeddings(t *testing.T) {
	c := openaiClient(warm(t), nodeKey)
	list, err := c.Models.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Data) != 1 || list.Data[0].ID != model {
		t.Errorf("models %+v", list.Data)
	}
	emb, err := c.Embeddings.New(context.Background(), openai.EmbeddingNewParams{Model: model,
		Input: openai.EmbeddingNewParamsInputUnion{OfString: openai.String("hi")}})
	if err != nil {
		t.Fatal(err)
	}
	if len(emb.Data) != 1 || len(emb.Data[0].Embedding.OfFloatArray) != 2 {
		t.Errorf("embeddings %+v", emb.Data)
	}
}

func wantOpenAI(t *testing.T, err error, status int, code, msg string) {
	t.Helper()
	var e *openai.Error
	if !errors.As(err, &e) {
		t.Fatalf("got %T %v, want *openai.Error", err, err)
	}
	if e.StatusCode != status || e.Code != code || !strings.Contains(e.Message, msg) {
		t.Fatalf("status %d, code %q, message %q; want %d, %q, %q", e.StatusCode, e.Code, e.Message, status, code, msg)
	}
	if e.Response.Header.Get("X-Request-ID") == "" {
		t.Error("the error carries no X-Request-ID")
	}
}

func TestOpenAIErrors(t *testing.T) {
	url := warm(t)
	ask := func(url, key, m, prompt string) error {
		c := openaiClient(url, key)
		_, err := c.Chat.Completions.New(context.Background(), chat(m, prompt))
		return err
	}
	t.Run("wrong key", func(t *testing.T) { wantOpenAI(t, ask(url, "nope", model, "hi"), 401, "", "berth key") })
	t.Run("unknown model", func(t *testing.T) { wantOpenAI(t, ask(url, nodeKey, "nope", "hi"), 404, "", "no engine") })
	t.Run("engine refuses", func(t *testing.T) {
		wantOpenAI(t, ask(url, nodeKey, model, sayRefuse), 400, "bad_sampler", "bad sampler")
	})
	t.Run("engine drops", func(t *testing.T) {
		wantOpenAI(t, ask(url, nodeKey, model, sayDrop), 502, "engine_unreachable", "did not answer")
	})
	t.Run("start fails", func(t *testing.T) {
		err := ask(broken(t), nodeKey, model, "hi")
		wantOpenAI(t, err, 503, "engine_oom", "out of memory")
		var e *openai.Error
		if errors.As(err, &e); e.Response.Header.Get("Retry-After") == "" {
			t.Error("a 503 without Retry-After")
		}
	})
}

// wantStreamError takes the reason from an HTTP error or from the event.
func wantStreamError(t *testing.T, api string, err error, want string) {
	t.Helper()
	var e *openai.Error
	if err == nil || (!errors.As(err, &e) || e.Code != want) && !strings.Contains(err.Error(), want) {
		t.Errorf("%s: %v, want %s", api, err, want)
	}
}

// Once a cold start sent the stream's headers, a failure can only reach the
// client as an event. A stream that just ends reads as an empty answer.
func TestOpenAIStreamErrors(t *testing.T) {
	for _, tc := range []struct {
		name, prompt, want string
		gw                 func(*testing.T) string
	}{
		{"engine refuses, warm", sayRefuse, "bad_sampler", warm},
		{"engine refuses, cold", sayRefuse, "bad_sampler", cold},
		{"engine drops, warm", sayDrop, "engine_unreachable", warm},
		{"engine drops, cold", sayDrop, "engine_unreachable", cold},
		{"start fails", "hi", "engine_oom", broken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := streamChat(tc.gw(t), tc.prompt)
			wantStreamError(t, "chat", err, tc.want)
			c := openaiClient(tc.gw(t), nodeKey)
			s := c.Responses.NewStreaming(context.Background(), respond(tc.prompt))
			defer s.Close()
			for s.Next() {
				t.Errorf("responses: event %s before the error", s.Current().Type)
			}
			wantStreamError(t, "responses", s.Err(), tc.want)
		})
	}
}
