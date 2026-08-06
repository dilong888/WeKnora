package vlm

import (
	"encoding/json"
	"strings"
	"testing"

	openai "github.com/sashabaranov/go-openai"
)

func TestThinkingVLMRequestMarshal(t *testing.T) {
	req := thinkingVLMRequest{
		ChatCompletionRequest: openai.ChatCompletionRequest{Model: "doubao-seed-2-1-pro-260628"},
		Thinking:              &thinkingConfig{Type: "disabled"},
	}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(data), `"thinking":{"type":"disabled"}`) {
		t.Fatalf("thinking block missing from request body: %s", data)
	}
}
