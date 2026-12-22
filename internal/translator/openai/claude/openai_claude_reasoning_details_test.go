package claude

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	sigcompat "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
)

// The gateway uses index 0 for both calls, then omits the ID on argument continuations.
var geminiReasoningDetailsChunks = []string{
	`{"choices":[{"delta":{"content":"Checking.","reasoning_details":[{"type":"content","text":"Checking.","signature":"content-signature","extra":{"n":9007199254740993}}]}}]}`,
	`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_bash","type":"function","function":{"name":"Bash","arguments":"{\"command\":"}}],"reasoning_details":[{"type":"tool","text":"Bash","signature":"AY89..."}]}}]}`,
	`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"echo hi\"}"}}]}}]}`,
	`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_read","type":"function","function":{"name":"Read","arguments":"{\"file_path\":"}}],"reasoning_details":[{"type":"tool","text":"Read","signature":"read-signature"}]}}]}`,
	`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_read","function":{"arguments":"\"/etc/hosts\"}"}}]}}]}`,
	`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
}

const geminiReasoningDetails = `[{"type":"content","text":"Checking.","signature":"content-signature","extra":{"n":9007199254740993}},{"type":"tool","text":"Bash","signature":"AY89..."},{"type":"tool","text":"Read","signature":"read-signature"}]`

func replayAssistantMessage(events []sseEvent) *ojson.Doc {
	replay := ojson.NewDocString(`{"messages":[{"role":"assistant","content":[]}]}`)
	var block *ojson.Doc
	for _, event := range events {
		payload := ojson.Parse(event.Payload)
		switch event.Type {
		case "content_block_start":
			block = ojson.NewDocString(payload.Get("content_block").Raw)
		case "content_block_delta":
			switch payload.Get("delta.type").String() {
			case "thinking_delta":
				_ = block.Set("thinking", block.Get("thinking").String()+payload.Get("delta.thinking").String())
			case "signature_delta":
				_ = block.Set("signature", block.Get("signature").String()+payload.Get("delta.signature").String())
			case "text_delta":
				_ = block.Set("text", block.Get("text").String()+payload.Get("delta.text").String())
			case "input_json_delta":
				_ = block.SetRaw("input", payload.Get("delta.partial_json").String())
			}
		case "content_block_stop":
			_ = replay.SetRawBytes("messages.0.content.-1", block.Bytes())
		}
	}
	return replay
}

type nonStreamConverter struct {
	name string
	fn   func([]byte) []byte
}

func nonStreamConverters() []nonStreamConverter {
	return []nonStreamConverter{
		{"nonstream", func(raw []byte) []byte {
			return ConvertOpenAIResponseToClaudeNonStream(context.Background(), "", nil, nil, raw, nil)
		}},
		{"stream-disabled", func(raw []byte) []byte {
			var state any
			return ConvertOpenAIResponseToClaude(context.Background(), "", []byte(`{}`), nil, append([]byte("data: "), raw...), &state)[0]
		}},
	}
}

func TestStreaming_ReusedToolIndexIssue646(t *testing.T) {
	events := runStream(t, streamReq, geminiReasoningDetailsChunks...)
	assertSequentialContentBlocks(t, events)
	starts := toolUseStarts(events)
	if len(starts) != 2 {
		t.Fatalf("tool blocks = %d, want 2", len(starts))
	}
	for i, want := range []struct{ id, name string }{{"call_bash", "Bash"}, {"call_read", "Read"}} {
		block := ojson.Get(starts[i].Payload, "content_block")
		if block.Get("id").String() != want.id || block.Get("name").String() != want.name {
			t.Fatalf("tool %d = %s", i, block.Raw)
		}
	}
	var arguments []string
	for _, event := range events {
		if ojson.Get(event.Payload, "delta.type").String() == "input_json_delta" {
			arguments = append(arguments, ojson.Get(event.Payload, "delta.partial_json").String())
		}
	}
	if want := []string{`{"command":"echo hi"}`, `{"file_path":"/etc/hosts"}`}; !reflect.DeepEqual(arguments, want) {
		t.Fatalf("arguments = %q, want %q", arguments, want)
	}
	if got := lastStopReason(events); got != "tool_use" {
		t.Fatalf("stop reason = %q", got)
	}
}

func TestReasoningDetails_StreamReplayIssue646(t *testing.T) {
	events := runStream(t, streamReq, geminiReasoningDetailsChunks...)
	assertSequentialContentBlocks(t, events)
	replay := replayAssistantMessage(events)
	out, err := ConvertClaudeRequestToOpenAI("gemini", replay.Bytes(), true)
	if err != nil {
		t.Fatal(err)
	}
	if got := ojson.GetBytes(out, "messages.0.reasoning_details").Raw; got != geminiReasoningDetails {
		t.Fatalf("reasoning_details = %s, want %s", got, geminiReasoningDetails)
	}
	if got := ojson.GetBytes(out, "messages.0.tool_calls.#").Int(); got != 2 {
		t.Fatalf("replayed tool calls = %d, want 2", got)
	}
}

func TestReasoningDetails_NonStreamReplay(t *testing.T) {
	for _, convert := range nonStreamConverters() {
		t.Run(convert.name, func(t *testing.T) {
			raw := ojson.NewDocString(`{"choices":[{"message":{"content":"done"},"finish_reason":"stop"}]}`)
			_ = raw.SetRaw("choices.0.message.reasoning_details", geminiReasoningDetails)
			response := convert.fn(raw.Bytes())
			replay := ojson.NewDocString(`{"messages":[{"role":"assistant"}]}`)
			_ = replay.SetRaw("messages.0.content", ojson.GetBytes(response, "content").Raw)
			out, err := ConvertClaudeRequestToOpenAIWithCompat("gemini", replay.Bytes(), true)
			if err != nil {
				t.Fatal(err)
			}
			if got := ojson.GetBytes(out, "messages.0.reasoning_details").Raw; got != geminiReasoningDetails {
				t.Fatalf("reasoning_details = %s, want %s", got, geminiReasoningDetails)
			}
		})
	}
}

func TestReasoningDetails_ReplayValidation(t *testing.T) {
	carrier := func(payload string) string {
		return reasoningDetailsSignaturePrefix + base64.StdEncoding.EncodeToString([]byte(payload))
	}
	for _, tc := range []struct{ name, role, signature, want string }{
		{"assistant", "assistant", carrier(geminiReasoningDetails), geminiReasoningDetails},
		{"user", "user", carrier(geminiReasoningDetails), ""},
		{"ordinary-signature", "assistant", "ordinary-signature", ""},
		{"bad-base64", "assistant", reasoningDetailsSignaturePrefix + "!", ""},
		{"bad-json", "assistant", carrier(`[{`), ""},
		{"not-array", "assistant", carrier(`{"signature":"x"}`), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replay := ojson.NewDocString(`{"messages":[{"content":[{"type":"thinking","thinking":"carrier"},{"type":"text","text":"hello"}]}]}`)
			_ = replay.Set("messages.0.role", tc.role)
			_ = replay.Set("messages.0.content.0.signature", tc.signature)
			out, err := ConvertClaudeRequestToOpenAI("gemini", replay.Bytes(), true)
			if err != nil {
				t.Fatal(err)
			}
			if got := ojson.GetBytes(out, "messages.0.reasoning_details").Raw; got != tc.want {
				t.Fatalf("reasoning_details = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestReasoningDetails_FinalAnswerStaysLastIssue646(t *testing.T) {
	events := runStream(t, streamReq,
		`{"choices":[{"delta":{"content":"PONG"}}]}`,
		`{"choices":[{"delta":{"reasoning_details":[{"type":"content","text":"PONG","signature":"content-signature"}]},"finish_reason":"stop"}]}`)
	assertSequentialContentBlocks(t, events)
	var lastBlockType string
	for _, event := range events {
		if event.Type == "content_block_start" {
			lastBlockType = ojson.Get(event.Payload, "content_block.type").String()
		}
	}
	if lastBlockType != "text" {
		t.Fatalf("last block = %q, want text so Claude Code prints the final answer", lastBlockType)
	}
}

func TestStreaming_NoReasoningDetailsAddsNoSignature(t *testing.T) {
	events := runStream(t, streamReq, `{"choices":[{"delta":{"content":"hello"},"finish_reason":"stop"}]}`)
	for _, event := range events {
		if strings.Contains(event.Payload, "signature") || ojson.Get(event.Payload, "content_block.type").String() == "thinking" {
			t.Fatalf("unexpected reasoning block: %s", event.Payload)
		}
	}
}

func TestToolCallExtraContent_StreamAndNonStreamReplay(t *testing.T) {
	const bashSig = "AY89a19LTTNjnK9Xr52Aw0QIGTMzx8d3UV75IMuC8=="
	const readSig = "AY89a19SECOND_SIGNATURE=="

	streamChunks := []string{
		`{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_bash","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"echo hi\"}"},"extra_content":{"google":{"thought_signature":"` + bashSig + `"}}}]}}]}`,
		`{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_read","type":"function","function":{"name":"Read","arguments":"{\"file_path\":\"/tmp/a\"}"},"extra_content":{"google":{"thought_signature":"` + readSig + `"}}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	}
	events := runStream(t, streamReq, streamChunks...)
	assertSequentialContentBlocks(t, events)
	replay := replayAssistantMessage(events)

	out, err := ConvertClaudeRequestToOpenAI("gemini-2.5-pro", replay.Bytes(), true)
	if err != nil {
		t.Fatal(err)
	}
	if got := ojson.GetBytes(out, "messages.0.tool_calls.0.extra_content.google.thought_signature").String(); got != bashSig {
		t.Fatalf("tool_calls[0] thought_signature = %q, want %q", got, bashSig)
	}
	if got := ojson.GetBytes(out, "messages.0.tool_calls.1.extra_content.google.thought_signature").String(); got != readSig {
		t.Fatalf("tool_calls[1] thought_signature = %q, want %q", got, readSig)
	}

	// Positional fallback when an intermediary shim rewrote tool_use IDs.
	rewritten := ojson.NewDocString(string(replay.Bytes()))
	_ = rewritten.Set("messages.0.content.0.id", "toolu_shim_1")
	_ = rewritten.Set("messages.0.content.1.id", "toolu_shim_2")
	outRewritten, err := ConvertClaudeRequestToOpenAI("gemini-2.5-pro", rewritten.Bytes(), true)
	if err != nil {
		t.Fatal(err)
	}
	if got := ojson.GetBytes(outRewritten, "messages.0.tool_calls.0.extra_content.google.thought_signature").String(); got != bashSig {
		t.Fatalf("rewritten tool_calls[0] thought_signature = %q, want %q", got, bashSig)
	}
	if got := ojson.GetBytes(outRewritten, "messages.0.tool_calls.1.extra_content.google.thought_signature").String(); got != readSig {
		t.Fatalf("rewritten tool_calls[1] thought_signature = %q, want %q", got, readSig)
	}

	// Non-streaming round-trip (both ConvertOpenAIResponseToClaudeNonStream and stream-disabled).
	rawNonStream := []byte(`{"id":"c1","model":"gemini-2.5-pro","choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_bash","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"echo hi\"}"},"extra_content":{"google":{"thought_signature":"` + bashSig + `"}}}]},"finish_reason":"tool_calls"}]}`)
	for _, tc := range nonStreamConverters() {
		t.Run(tc.name, func(t *testing.T) {
			resp := tc.fn(rawNonStream)
			req := ojson.NewDocString(`{"messages":[{"role":"assistant"}]}`)
			_ = req.SetRaw("messages.0.content", ojson.GetBytes(resp, "content").Raw)
			outNS, err := ConvertClaudeRequestToOpenAI("gemini-2.5-pro", req.Bytes(), true)
			if err != nil {
				t.Fatal(err)
			}
			if got := ojson.GetBytes(outNS, "messages.0.tool_calls.0.extra_content.google.thought_signature").String(); got != bashSig {
				t.Fatalf("%s: thought_signature = %q, want %q", tc.name, got, bashSig)
			}
		})
	}
}

func TestToolCallExtraContent_GeminiUnsignedFallbackAndNonGeminiUntouched(t *testing.T) {
	req := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"Bash","input":{"command":"echo hi"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"hi"}]}]}`)

	for _, geminiModel := range []string{"gemini-2.5-pro", "google/gemini-2.5-pro(high)"} {
		outGemini, err := ConvertClaudeRequestToOpenAI(geminiModel, req, true)
		if err != nil {
			t.Fatal(err)
		}
		if got := ojson.GetBytes(outGemini, "messages.0.tool_calls.0.extra_content.google.thought_signature").String(); got != sigcompat.GeminiSkipThoughtSignatureValidator {
			t.Fatalf("%s: gemini fallback thought_signature = %q, want %q", geminiModel, got, sigcompat.GeminiSkipThoughtSignatureValidator)
		}
	}

	for _, nonGeminiModel := range []string{"gpt-5.2", "gemini-hosted/gpt-5.2"} {
		outNonGemini, err := ConvertClaudeRequestToOpenAI(nonGeminiModel, req, true)
		if err != nil {
			t.Fatal(err)
		}
		if ojson.GetBytes(outNonGemini, "messages.0.tool_calls.0.extra_content").Exists() {
			t.Fatalf("%s: non-gemini model must not receive extra_content: %s", nonGeminiModel, outNonGemini)
		}
	}

	// Cross-model switch from a reasoning model that emitted text-only reasoning_details
	// (no tool signature) still needs the Gemini fallback sentinel on its tool_calls.
	textOnlyCarrier := reasoningDetailsSignaturePrefix + base64.StdEncoding.EncodeToString([]byte(`[{"type":"reasoning.text","text":"thinking"}]`))
	reqTextDetails := []byte(`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":".","signature":"` + textOnlyCarrier + `"},{"type":"tool_use","id":"call_1","name":"Bash","input":{"command":"echo hi"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"hi"}]}]}`)
	outTextDetails, err := ConvertClaudeRequestToOpenAI("gemini-2.5-pro", reqTextDetails, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := ojson.GetBytes(outTextDetails, "messages.0.tool_calls.0.extra_content.google.thought_signature").String(); got != sigcompat.GeminiSkipThoughtSignatureValidator {
		t.Fatalf("text-only reasoning_details fallback thought_signature = %q, want %q", got, sigcompat.GeminiSkipThoughtSignatureValidator)
	}
}
