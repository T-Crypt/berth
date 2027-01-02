// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package sdk

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

func anthropicClient(url, key string) anthropic.Client {
	return anthropic.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(url),
		option.WithAPIKey(key), option.WithMaxRetries(0))
}

func message(model, prompt string) anthropic.MessageNewParams {
	return anthropic.MessageNewParams{
		Model:     anthropic.Model(model),
		MaxTokens: 64,
		Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(prompt))},
		Tools: []anthropic.ToolUnionParam{anthropic.ToolUnionParamOfTool(
			anthropic.ToolInputSchemaParam{Properties: weatherSchema["properties"]}, "weather")},
	}
}

// streamMessage reads a message stream to its end.
func streamMessage(url, prompt string) (anthropic.Message, error) {
	c := anthropicClient(url, nodeKey)
	s := c.Messages.NewStreaming(context.Background(), message(model, prompt))
	defer s.Close()
	var acc anthropic.Message
	for s.Next() {
		if err := acc.Accumulate(s.Current()); err != nil {
			return acc, err
		}
	}
	return acc, s.Err()
}

func checkMessage(t *testing.T, got anthropic.Message, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if got.StopReason != "tool_use" || len(got.Content) != 2 || got.Content[0].Text != "Checking." {
		t.Fatalf("stop %q, content %+v", got.StopReason, got.Content)
	}
	if use := got.Content[1]; use.ID != "toolu_1" || use.Name != "weather" || strings.ReplaceAll(string(use.Input), " ", "") != `{"city":"Oslo"}` {
		t.Fatalf("tool call %q %s(%s)", use.ID, use.Name, use.Input)
	}
}

func TestAnthropicMessages(t *testing.T) {
	up(t, func(t *testing.T, url string) {
		c := anthropicClient(url, nodeKey)
		got, err := c.Messages.New(context.Background(), message(model, "hi"))
		if err != nil {
			t.Fatal(err)
		}
		checkMessage(t, *got, nil)
	})
}

func TestAnthropicMessagesStream(t *testing.T) {
	up(t, func(t *testing.T, url string) {
		got, err := streamMessage(url, "hi")
		checkMessage(t, got, err)
	})
	// The stream opens with the gateway's comment, which the SDK must skip.
	t.Run("fallback", func(t *testing.T) {
		got, err := streamMessage(behindFallback(t), "hi")
		checkMessage(t, got, err)
	})
}

func TestAnthropicCountTokens(t *testing.T) {
	c := anthropicClient(warm(t), nodeKey)
	got, err := c.Messages.CountTokens(context.Background(), anthropic.MessageCountTokensParams{Model: model,
		Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("hi"))}})
	if err != nil {
		t.Fatal(err)
	}
	if got.InputTokens != 5 {
		t.Errorf("%d tokens, want 5", got.InputTokens)
	}
}

func wantAnthropic(t *testing.T, err error, status int, typ, msg string) {
	t.Helper()
	var e *anthropic.Error
	if !errors.As(err, &e) {
		t.Fatalf("got %T %v, want *anthropic.Error", err, err)
	}
	if e.StatusCode != status || string(e.Type()) != typ || !strings.Contains(e.RawJSON(), msg) {
		t.Fatalf("status %d, type %q, body %s; want %d, %q, %q", e.StatusCode, e.Type(), e.RawJSON(), status, typ, msg)
	}
}

func TestAnthropicErrors(t *testing.T) {
	url := warm(t)
	ask := func(url, key, m, prompt string) error {
		c := anthropicClient(url, key)
		_, err := c.Messages.New(context.Background(), message(m, prompt))
		return err
	}
	t.Run("wrong key", func(t *testing.T) {
		wantAnthropic(t, ask(url, "nope", model, "hi"), 401, "authentication_error", "berth key")
	})
	t.Run("unknown model", func(t *testing.T) {
		wantAnthropic(t, ask(url, nodeKey, "nope", "hi"), 404, "not_found_error", "no engine")
	})
	t.Run("engine refuses", func(t *testing.T) {
		wantAnthropic(t, ask(url, nodeKey, model, sayRefuse), 400, "invalid_request_error", "bad sampler")
	})
	t.Run("engine drops", func(t *testing.T) {
		wantAnthropic(t, ask(url, nodeKey, model, sayDrop), 502, "api_error", "engine_unreachable")
	})
	t.Run("start fails", func(t *testing.T) {
		wantAnthropic(t, ask(broken(t), nodeKey, model, "hi"), 503, "api_error", "engine_oom")
	})
}

// Once a cold start sent the stream's headers, a failure can only reach the
// client as an event. A stream that just ends reads as an empty answer.
func TestAnthropicStreamErrors(t *testing.T) {
	for _, tc := range []struct {
		name, prompt, want string
		gw                 func(*testing.T) string
	}{
		{"engine refuses, warm", sayRefuse, "bad sampler", warm},
		{"engine refuses, cold", sayRefuse, "bad sampler", cold},
		{"engine drops, warm", sayDrop, "engine_unreachable", warm},
		{"engine drops, cold", sayDrop, "engine_unreachable", cold},
		{"start fails", "hi", "engine_oom", broken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := streamMessage(tc.gw(t), tc.prompt)
			var e *anthropic.Error
			switch {
			case err == nil:
				t.Error("the stream ended with no error")
			case errors.As(err, &e):
				if !strings.Contains(e.RawJSON(), tc.want) {
					t.Errorf("body %s, want %s", e.RawJSON(), tc.want)
				}
			case !strings.Contains(err.Error(), tc.want):
				t.Errorf("%v, want %s", err, tc.want)
			}
		})
	}
}
