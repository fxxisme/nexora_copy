package app

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
)

const webImageInstruction = "Use the image generation tool to create exactly one image following the complete request below. Return the finished image directly."

// Evidence is sticky. A final tool_invoked=false must not erase an earlier
// image task, a refusal, or an incomplete stream.
type webImageEvidence struct {
	toolSeen  bool
	blocked   bool
	uncertain bool
}

func (e *webImageEvidence) observe(raw map[string]any, state *upstreamConversationState) {
	if raw == nil || raw["error"] != nil || raw["type"] == "error" {
		e.uncertain = true
	}
	if state.ToolInvoked == true || strings.EqualFold(state.TurnUseCase, "image gen") || state.TurnUseCase == "image_gen" {
		e.toolSeen = true
	}
	for _, value := range []any{raw, raw["v"]} {
		event, _ := value.(map[string]any)
		if imageTaskMetadata(event) {
			e.toolSeen = true
		}
		if event["blocked"] == true || event["is_blocked"] == true || imageRefusalPresent(event["refusal"]) {
			e.blocked = true
		}
		if event["type"] == "server_ste_metadata" {
			meta, _ := event["metadata"].(map[string]any)
			e.observeMetadata(meta)
		}
		if msg, ok := event["message"].(map[string]any); ok {
			e.observeMessage(msg)
		}
	}
	if ops, ok := raw["v"].([]any); ok && raw["o"] == "patch" {
		for _, op := range ops {
			patch, _ := op.(map[string]any)
			e.observePatch(patch)
		}
	} else {
		e.observePatch(raw)
	}
	if e.blocked {
		state.Blocked = true
	}
}

func (e *webImageEvidence) observePatch(op map[string]any) {
	value, _ := op["v"].(string)
	switch op["p"] {
	case "/message/metadata":
		meta, _ := op["v"].(map[string]any)
		e.observeMetadata(meta)
	case "/message/metadata/is_error":
		e.uncertain = e.uncertain || op["v"] == true
	case "/message/metadata/async_task_type", "/message/recipient":
		e.toolSeen = e.toolSeen || imageToolRecipient(value)
	case "/message/metadata/image_gen_async", "/message/metadata/image_gen_delayed", "/message/metadata/tool_invoked":
		e.toolSeen = e.toolSeen || op["v"] == true
	case "/message/metadata/image_gen_estimated_duration_ms":
		e.toolSeen = e.toolSeen || op["v"] != nil
	case "/message/metadata/async_task_id":
		e.toolSeen = e.toolSeen || value != ""
	case "/async_status", "/message/metadata/async_status":
		e.toolSeen = e.toolSeen || value != ""
	case "/message/metadata/blocked", "/message/metadata/is_blocked":
		e.blocked = e.blocked || op["v"] == true
	case "/message/refusal", "/message/metadata/refusal":
		e.blocked = e.blocked || imageRefusalPresent(op["v"])
	}
}

func imageTaskMetadata(meta map[string]any) bool {
	return meta["async_task_type"] == "image_gen" || meta["async_task_id"] != nil ||
		strAny(meta["async_status"], "") != "" ||
		meta["image_gen_async"] == true || meta["image_gen_delayed"] == true ||
		meta["image_gen_estimated_duration_ms"] != nil || meta["tool_invoked"] == true
}

func imageToolRecipient(recipient string) bool {
	return strings.HasPrefix(recipient, "image_gen") || recipient == "dalle" || strings.HasPrefix(recipient, "dalle.") || recipient == "t2uay3k.sj1i4kz"
}

func imageRefusalPresent(value any) bool {
	return value != nil && value != false && value != ""
}

func (e *webImageEvidence) observeMetadata(meta map[string]any) {
	e.toolSeen = e.toolSeen || imageTaskMetadata(meta)
	e.uncertain = e.uncertain || meta["is_error"] == true
	e.blocked = e.blocked || imageRefusalPresent(meta["refusal"]) || meta["blocked"] == true || meta["is_blocked"] == true
}

func (e *webImageEvidence) observeMessage(msg map[string]any) {
	if isUserMessage(msg) {
		return
	}
	author, _ := msg["author"].(map[string]any)
	meta, _ := msg["metadata"].(map[string]any)
	e.observeMetadata(meta)
	if author["role"] == "tool" || imageToolRecipient(strAny(msg["recipient"], "")) {
		e.toolSeen = true
	}
	if imageRefusalPresent(msg["refusal"]) || msg["blocked"] == true || msg["is_blocked"] == true {
		e.blocked = true
	}
}

func (e *webImageEvidence) observeTurn(conv map[string]any, messages []map[string]any) {
	e.blocked = e.blocked || conv["blocked"] == true || conv["is_blocked"] == true
	for _, msg := range messages {
		e.observeMessage(msg)
	}
}

// Only a complete stream with no earlier evidence of a tool is eligible.
func noImageToolResult(ctx context.Context, message string) error {
	reply := imageTextReplyFailure(message)
	if kind := imageReplyOf(reply); kind.limit() || kind == replyPolicy {
		return reply
	}
	imageTimingFrom(ctx).add("no_tool_turns", 1)
	if strings.TrimSpace(message) == "" {
		return imagePhaseFailure(imageNotInvoked, errImageToolNotInvoked)
	}
	if imageParametersOnly(message) {
		return imagePhaseFailure(imageNotInvoked, errImageParametersOnly)
	}
	if imageReplyOf(reply) == replyTechnical {
		return imagePhaseFailure(imageNotInvoked, reply)
	}
	return reply
}

var imageToolSize = regexp.MustCompile(`^[1-9][0-9]{0,4}x[1-9][0-9]{0,4}$`)

// Accept only standalone tool arguments. Never treat prose
// containing an example, a refusal or an error as a request to try again.
func imageParametersOnly(message string) bool {
	text := strings.TrimSpace(message)
	if first, rest, ok := strings.Cut(text, "\n"); ok && (first == "```json" || first == "```") && strings.HasSuffix(rest, "```") {
		text = strings.TrimSpace(strings.TrimSuffix(rest, "```"))
	}
	var params struct {
		References []string `json:"referenced_image_ids"`
		Size       string   `json:"size"`
		Count      int      `json:"n"`
		Prompt     string   `json:"prompt"`
		Quality    string   `json:"quality"`
		Background string   `json:"background"`
		Format     string   `json:"output_format"`
	}
	if !json.Valid([]byte(text)) {
		return false
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&params) != nil {
		return false
	}
	for _, id := range params.References {
		if strings.TrimSpace(id) != "" {
			return true
		}
	}
	return params.Count > 0 && imageToolSize.MatchString(params.Size)
}
