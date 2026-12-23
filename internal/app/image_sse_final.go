package app

import (
	"context"
	"io"
	"strings"
	"time"
)

// A fresh conversation is submitted for each image. A completed tool result
// may be followed by a final assistant message explicitly parented to it.
type imageFinalSignal struct {
	cid, messageID             string
	output, finished, endTurn  bool
	pointer                    imagePointer
	role, parentTool           string
	rejected                   string
	reported, returned         bool
	sawAsset, sideband         bool
	assetFinished, assetEnded  bool
	assistantEnded             time.Time
	mismatchKind               string
	structureKind, structureOp string
	setupEdit, metadataMerge   bool
	assistantLink              string
}

// An event that neither carries a message nor edits one cannot supply a
// terminal patch. Its message_id may refer to an earlier part of the turn.
func imageSidebandEvent(ev, m map[string]any) bool {
	if ev["o"] != nil || ev["p"] != nil || ev["message"] != nil || m["message"] != nil ||
		m["v"] != nil || m["o"] != nil || m["p"] != nil || m["current_node"] != nil {
		return false
	}
	switch m["type"] {
	case "message_marker", "server_ste_metadata", "title_generation", "resume_conversation_token", "input_message":
		return true
	}
	return false
}

func imageAssistantLink(msg map[string]any, parent string) string {
	author, _ := msg["author"].(map[string]any)
	content, _ := msg["content"].(map[string]any)
	meta, _ := msg["metadata"].(map[string]any)
	linked := false
	for _, key := range []string{"parent_id", "parent_message_id"} {
		for _, obj := range []map[string]any{msg, meta} {
			if id, ok := obj[key]; ok {
				if id != parent {
					return "conflict"
				}
				linked = true
			}
		}
	}
	if !linked || parent == "" {
		return "missing"
	}
	if author["role"] != "assistant" || content["content_type"] != "text" ||
		excludedImageAsset(msg) || hasImageAssetPointer(content) || strAny(meta["async_task_type"], "") != "" ||
		strAny(msg["recipient"], "all") != "all" {
		return "other"
	}
	return "linked"
}

func (f *imageFinalSignal) snapshot(m, msg map[string]any, state *upstreamConversationState, requestID string) {
	id := strAny(msg["id"], "")
	if isUserMessage(msg) && requestID != "" && id != requestID {
		f.reject("user_mismatch")
	}
	author, _ := msg["author"].(map[string]any)
	role := strAny(author["role"], "")
	switch {
	case f.parentTool != "":
		if id != f.messageID || imageAssistantLink(msg, f.parentTool) != "linked" {
			f.reject("message_changed")
		}
	case f.pointer.id != "" && id != f.messageID:
		if role != "assistant" || !f.finished {
			f.reject("message_changed")
		} else {
			f.assistantLink = imageAssistantLink(msg, f.messageID)
			if f.role == "tool" && id != "" && f.assistantLink == "linked" {
				f.parentTool = f.messageID
			} else {
				f.reject("unlinked_assistant")
			}
		}
	}
	f.messageID, f.role = id, role
	f.output = imageGenerationOutput(msg) && !excludedImageAsset(msg)
	if f.parentTool == "" {
		f.pointer = imagePointer{}
		if p, ok := firstStreamImage(state.FileIDs, state.SedimentIDs); ok && f.output && streamImagePointer(m, p) {
			f.pointer = p
		}
	}
	f.finished = msg["status"] == "finished_successfully"
	f.endTurn = msg["end_turn"] == true
}

// Keep the first disqualifier even when a later message looks complete.
// Continue observing status fields for diagnostics, never to undo rejection.
func (f *imageFinalSignal) reject(reason string) {
	if f.rejected == "" {
		f.rejected = reason
	}
}

func (f *imageFinalSignal) rejectTarget(kind string) {
	if f.rejected == "" {
		f.mismatchKind = kind
		f.reject("target_mismatch")
	}
}

// Keep patch diagnostics bounded: never put raw paths, values or IDs in logs.
func (f *imageFinalSignal) rejectStructure(kind string, op map[string]any) {
	if f.structureKind == "" {
		f.structureKind = kind
		switch action, _ := op["o"].(string); action {
		case "append", "add", "replace", "remove":
			f.structureOp = action
		default:
			f.structureOp = "other"
		}
	}
	f.reject("structure_changed")
}

// Appending bookkeeping fields does not replace the message's metadata.
// Never consume a status, change of identity or asset from such a patch.
func imageBookkeepingPatch(op map[string]any) bool {
	meta, ok := op["v"].(map[string]any)
	if !ok || op["o"] != "append" || hasImageAssetPointer(meta) {
		return false
	}
	for key := range meta {
		switch key {
		case "parent_id", "parent_message_id", "message_id", "conversation_id", "async_task_id", "async_task_type",
			"generation", "is_preview", "blocked", "is_blocked", "refusal", "attachments", "recipient", "tool_invoked", "turn_use_case":
			return false
		}
	}
	return true
}

func (f *imageFinalSignal) observe(ev map[string]any, state *upstreamConversationState, d *sseImageDownload, requestID string) bool {
	for i, value := range []any{ev, ev["v"]} {
		m, _ := value.(map[string]any)
		if m["type"] == "input_message" && requestID != "" {
			if id := strAny(m["message_id"], ""); id != "" && id != requestID {
				f.reject("user_mismatch")
			}
			input, _ := m["input_message"].(map[string]any)
			if id := strAny(input["id"], ""); id != "" && id != requestID {
				f.reject("user_mismatch")
			}
		}
		if id := strAny(m["conversation_id"], ""); id != "" {
			if f.cid != "" && f.cid != id {
				f.reject("conversation_changed")
			}
			f.cid = id
		}
		if msg, ok := m["message"].(map[string]any); ok {
			f.snapshot(m, msg, state, requestID)
		}
		// A v1 envelope may name the incoming snapshot, not the previous
		// message. Patches must still target the currently bound message.
		target := f.messageID
		if i == 0 && m["message"] == nil && (m["o"] == nil || m["o"] == "add") && strAny(m["p"], "") == "" {
			v, _ := m["v"].(map[string]any)
			if incoming, ok := v["message"].(map[string]any); ok {
				target = strAny(incoming["id"], "")
			}
		}
		if id := strAny(m["message_id"], ""); id != "" && target != "" && id != target {
			if imageSidebandEvent(ev, m) {
				f.sideband = true
				continue
			}
			switch {
			case ev["o"] == "patch" || strings.HasPrefix(strAny(ev["p"], ""), "/message"):
				f.rejectTarget("patch")
			case m["message"] != nil || target != f.messageID:
				f.rejectTarget("snapshot")
			default:
				f.rejectTarget("event")
			}
			return false
		}
		if id := strAny(m["current_node"], ""); id != "" && f.pointer.id != "" && id != target {
			f.reject("node_changed")
		}
	}
	for _, item := range imagePatchOps(ev) {
		op, _ := item.(map[string]any)
		if id := strAny(op["message_id"], ""); id != "" && id != f.messageID {
			f.rejectTarget("patch")
			continue
		}
		if id := strAny(op["conversation_id"], ""); id != "" && id != f.cid {
			f.reject("conversation_changed")
			continue
		}
		path := strAny(op["p"], "")
		set := op["o"] == "replace" || op["o"] == "add"
		switch path {
		case "/message/status":
			f.finished = set && op["v"] == "finished_successfully"
		case "/message/end_turn":
			f.endTurn = set && op["v"] == true
		case "/message", "/message/id", "/message/author", "/message/author/role":
			f.rejectStructure("identity", op)
		case "/message/metadata", "/message/content", "/message/content/parts", "/message/content/content_type":
			// Updates to an earlier non-image message cannot complete a turn.
			// A subsequent image must bind its own structured pointer and status.
			if !f.output && !f.sawAsset && f.pointer.id == "" && len(state.FileIDs)+len(state.SedimentIDs) == 0 &&
				!hasImageAssetPointer(op["v"]) {
				f.setupEdit = true
			} else if path == "/message/metadata" && imageBookkeepingPatch(op) {
				f.metadataMerge = true
			} else if path == "/message/metadata" {
				f.rejectStructure("metadata", op)
			} else {
				f.rejectStructure("content", op)
			}
		case "/message/metadata/async_task_type":
			if f.parentTool != "" || op["v"] != "image_gen" {
				f.reject("task_changed")
			}
		case "/message/recipient", "/message/parent_id", "/message/parent_message_id", "/message/metadata/parent_id", "/message/metadata/parent_message_id":
			if f.parentTool != "" {
				f.rejectStructure("parent", op)
			}
		default:
			if f.parentTool != "" && strings.HasPrefix(path, "/message/content/parts/") {
				if _, text := op["v"].(string); !text || strings.HasSuffix(path, "/asset_pointer") {
					f.rejectStructure("assistant_part", op)
				}
			}
			if strings.HasPrefix(path, "/message/content/parts/") && f.output {
				if p, ok := firstStreamImage(state.FileIDs, state.SedimentIDs); ok && streamImagePointer(op, p) {
					f.pointer = p
				} else if op["o"] == "remove" || op["o"] == "replace" && !strings.Contains(strings.TrimPrefix(path, "/message/content/parts/"), "/") {
					f.rejectStructure("asset_part", op)
				}
			}
		}
	}
	if f.pointer.id != "" && f.parentTool == "" {
		f.sawAsset = true
		f.assetFinished = f.assetFinished || f.finished
		f.assetEnded = f.assetEnded || f.endTurn
	} else if f.sawAsset && f.role == "assistant" && f.endTurn && f.assistantEnded.IsZero() {
		f.assistantEnded = time.Now()
	}
	if state.Blocked || state.ToolInvoked == false || strings.EqualFold(state.TurnUseCase, "text") {
		f.reject("conflict")
	}
	if len(state.FileIDs)+len(state.SedimentIDs) > 1 {
		f.reject("multiple_pointers")
	}
	return f.rejected == "" && f.finished && f.endTurn && f.messageID != "" &&
		state.MessageID == f.messageID && d != nil && d.pointer == f.pointer && d.cid == f.cid &&
		d.matches(state.ConversationID, state.FileIDs, state.SedimentIDs)
}

// Report once per speculative download, using only fixed keys. A signal may
// have arrived while bytes were still in flight, or just before [DONE].
func (f *imageFinalSignal) record(m *imageTimings, streamEnd time.Time, done, uncertain, gif bool) {
	if m == nil {
		return
	}
	if f.sideband {
		m.add("sse_sideband_other_id", 1)
	}
	if f.mismatchKind != "" {
		m.add("sse_target_mismatch_"+f.mismatchKind, 1)
	}
	if f.setupEdit {
		m.add("sse_before_asset_edits", 1)
	}
	if f.metadataMerge {
		m.add("sse_metadata_merges", 1)
	}
	if f.structureKind != "" {
		m.add("sse_structure_"+f.structureKind, 1)
		m.add("sse_structure_op_"+f.structureOp, 1)
	}
	if f.assistantLink != "" {
		m.add("sse_assistant_parent_"+f.assistantLink, 1)
	}
	if !f.assistantEnded.IsZero() {
		m.add("sse_after_assistant_end_ms", streamEnd.Sub(f.assistantEnded).Milliseconds())
	}
	if f.returned {
		if f.parentTool != "" {
			m.add("sse_linked_assistant_returns", 1)
		}
		return
	}
	if f.assetFinished {
		m.add("sse_asset_finished", 1)
	}
	if f.assetEnded {
		m.add("sse_asset_end_turn", 1)
	}
	if !f.assistantEnded.IsZero() {
		m.add("sse_assistant_end_after_asset", 1)
	}
	reason := f.rejected
	if reason == "" {
		switch {
		case !done:
			reason = "interrupted"
		case uncertain || gif:
			reason = "conflict"
		case f.reported:
			reason = "stream_ended"
		case f.pointer.id == "":
			reason = "unbound_pointer"
		case f.messageID == "":
			reason = "missing_id"
		case !f.finished:
			if f.parentTool != "" {
				reason = "assistant_status"
			} else {
				reason = "missing_status"
			}
		case !f.endTurn:
			if f.parentTool != "" {
				reason = "assistant_end"
			} else {
				reason = "missing_end_turn"
			}
		default:
			reason = "mismatch"
		}
	}
	m.add("sse_final_skip_"+reason, 1)
}

// Reading can block indefinitely after the final message. Wake on download
// completion too, while keeping all selection state on the consuming goroutine.
func scanImageSSE(ctx context.Context, body io.ReadCloser, consume func(string) bool, ready func() <-chan struct{}, accept func() bool) error {
	events := make(chan string, 1)
	stop := make(chan struct{})
	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		defer close(events)
		err = scanSSE(body, func(event string) bool {
			select {
			case events <- event:
				return event != "[DONE]"
			case <-stop:
				return false
			}
		})
	}()
	defer func() {
		close(stop)
		body.Close()
		<-done
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-events:
			if !ok {
				return err
			}
			if !consume(event) {
				return nil
			}
		case <-ready():
			// Honour already buffered moderation, usage and replacement events.
			select {
			case event, ok := <-events:
				if !ok {
					return err
				}
				if !consume(event) {
					return nil
				}
			default:
				if accept() {
					return nil
				}
			}
		}
	}
}
