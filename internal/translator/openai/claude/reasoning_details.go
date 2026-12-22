package claude

import (
	"strings"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	sigcompat "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

const reasoningDetailsSignaturePrefix = "cliproxy-reasoning-details:"

type toolCallExtraContent struct {
	ID           string
	ExtraContent []byte
}

func rawReasoningDetails(details ojson.Result) [][]byte {
	if !details.IsArray() {
		return nil
	}
	var raw [][]byte
	details.ForEach(func(_, item ojson.Result) bool {
		raw = append(raw, []byte(item.Raw))
		return true
	})
	return raw
}

// Claude clients replay thinking signatures verbatim; keep provider metadata opaque.
// When only reasoning_details are present, encode the legacy JSON array unchanged.
// When tool_call extra_content (e.g. Google's extra_content.google.thought_signature)
// is present, wrap both in a backward-compatible carrier object under the same prefix.
func reasoningCarrierSignature(details [][]byte, extras []toolCallExtraContent) string {
	if len(details) == 0 && len(extras) == 0 {
		return ""
	}
	var payload []byte
	if len(extras) == 0 {
		payload = translatorcommon.JoinRawArray(details)
	} else {
		doc := ojson.NewDocString(`{}`)
		if len(details) > 0 {
			_ = doc.SetRawBytes("reasoning_details", translatorcommon.JoinRawArray(details))
		}
		items := make([][]byte, 0, len(extras))
		for _, extra := range extras {
			if len(extra.ExtraContent) == 0 {
				continue
			}
			item := ojson.NewDocString(`{"id":""}`)
			_ = item.Set("id", extra.ID)
			_ = item.SetRawBytes("extra_content", extra.ExtraContent)
			items = append(items, item.Bytes())
		}
		if len(items) == 0 && len(details) == 0 {
			return ""
		}
		if len(items) > 0 {
			_ = doc.SetRawBytes("tool_call_extra_content", translatorcommon.JoinRawArray(items))
		}
		payload = doc.Bytes()
	}
	return reasoningDetailsSignaturePrefix + base64.StdEncoding.EncodeToString(payload)
}

func reasoningCarrierBlock(details [][]byte, extras []toolCallExtraContent) []byte {
	sig := reasoningCarrierSignature(details, extras)
	if sig == "" {
		return nil
	}
	block := ojson.NewDocString(`{"type":"thinking","thinking":".","signature":""}`)
	_ = block.Set("signature", sig)
	return block.Bytes()
}

func decodeReasoningCarrier(signature string) ([]ojson.Result, []toolCallExtraContent) {
	encoded, ok := strings.CutPrefix(signature, reasoningDetailsSignaturePrefix)
	if !ok {
		return nil, nil
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || !ojson.ValidBytes(raw) {
		return nil, nil
	}
	parsed := ojson.ParseBytes(raw)
	if parsed.IsArray() {
		return parsed.Array(), nil
	}
	if !parsed.IsObject() {
		return nil, nil
	}
	var details []ojson.Result
	if rd := parsed.Get("reasoning_details"); rd.IsArray() {
		details = rd.Array()
	}
	var extras []toolCallExtraContent
	if ecList := parsed.Get("tool_call_extra_content"); ecList.IsArray() {
		ecList.ForEach(func(_, entry ojson.Result) bool {
			ec := entry.Get("extra_content")
			if ec.Exists() && ec.IsObject() {
				extras = append(extras, toolCallExtraContent{
					ID:           entry.Get("id").String(),
					ExtraContent: []byte(ec.Raw),
				})
			}
			return true
		})
	}
	if len(details) == 0 && len(extras) == 0 {
		return nil, nil
	}
	return details, extras
}

func collectToolCallExtraContents(toolCalls ojson.Result) []toolCallExtraContent {
	if !toolCalls.Exists() || !toolCalls.IsArray() {
		return nil
	}
	var extras []toolCallExtraContent
	toolCalls.ForEach(func(_, tc ojson.Result) bool {
		if ec := tc.Get("extra_content"); ec.Exists() && ec.IsObject() {
			extras = append(extras, toolCallExtraContent{
				ID:           util.SanitizeClaudeToolID(tc.Get("id").String()),
				ExtraContent: []byte(ec.Raw),
			})
		}
		return true
	})
	return extras
}

func collectAccumulatorExtraContents(accumulators map[int]*ToolCallAccumulator) []toolCallExtraContent {
	if len(accumulators) == 0 {
		return nil
	}
	var extras []toolCallExtraContent
	for _, index := range toolCallAccumulatorIndexes(accumulators) {
		acc := accumulators[index]
		if acc == nil || len(acc.ExtraContent) == 0 {
			continue
		}
		extras = append(extras, toolCallExtraContent{
			ID:           util.SanitizeClaudeToolID(acc.ID),
			ExtraContent: acc.ExtraContent,
		})
	}
	return extras
}

func reasoningDetailsHasToolSignature(details [][]byte) bool {
	for _, raw := range details {
		item := ojson.ParseBytes(raw)
		if item.Get("type").String() == "tool" && strings.TrimSpace(item.Get("signature").String()) != "" {
			return true
		}
	}
	return false
}

func attachToolCallExtraContents(isGeminiModel bool, toolCalls []*ojson.Doc, extras []toolCallExtraContent, hasToolReasoningSig bool) {
	if len(toolCalls) == 0 {
		return
	}
	attached := make([]bool, len(toolCalls))
	usedExtra := make([]bool, len(extras))

	// First pass: exact tool_call ID match.
	for i, tc := range toolCalls {
		id := tc.Get("id").String()
		if id == "" {
			continue
		}
		for j, extra := range extras {
			if !usedExtra[j] && extra.ID != "" && extra.ID == id {
				_ = tc.SetRawBytes("extra_content", extra.ExtraContent)
				attached[i] = true
				usedExtra[j] = true
				break
			}
		}
	}

	// Second pass: positional match when an intermediary shim rewrote tool_use IDs.
	for i, tc := range toolCalls {
		if attached[i] || i >= len(extras) || usedExtra[i] {
			continue
		}
		_ = tc.SetRawBytes("extra_content", extras[i].ExtraContent)
		attached[i] = true
		usedExtra[i] = true
	}

	// Third pass: for Gemini models whose history carries neither extra_content
	// nor a tool signature in reasoning_details (e.g. non-streaming replies or
	// cross-model switches from another reasoning model), attach Google's
	// documented sentinel so Vertex / AI Studio accepts the replay.
	if isGeminiModel && !hasToolReasoningSig {
		for i, tc := range toolCalls {
			if attached[i] {
				continue
			}
			_ = tc.Set("extra_content.google.thought_signature", sigcompat.GeminiSkipThoughtSignatureValidator)
		}
	}
}
