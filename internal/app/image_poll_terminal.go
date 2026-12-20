package app

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// A conversation can briefly look complete while an image is being attached.
// Text-only replies require the same terminal snapshot on consecutive checks.
// All terminal outcomes require an independent check for background tasks.
type imagePollTerminal struct {
	node, version, text string
	since               time.Time
	toolFailed          bool
}

func (t *imagePollTerminal) check(ctx context.Context, c *UpstreamClient, cid, requestID string, conv map[string]any) error {
	metrics := imageTimingFrom(ctx)
	candidate, reason := completedImageTurn(conv, requestID)
	if reason == "" {
		reason = c.imageTaskBlocker(ctx, cid)
	}
	if reason != "" {
		metrics.add(reason, 1)
		*t = imagePollTerminal{}
		return nil
	}
	// A completed tool explicitly reported failure. Unlike a text-only
	// snapshot, this is a positive terminal signal once tasks are ruled out.
	if candidate.toolFailed {
		metrics.add("poll_tool_failed", 1)
		return &imageTextReplyError{message: candidate.text, toolFailed: true}
	}
	if candidate.node != t.node || candidate.version != t.version || candidate.text != t.text {
		*t = candidate
		t.since = time.Now()
	} else if t.text == "" && time.Since(t.since) >= 15*time.Second {
		metrics.add("poll_final_empty", 1)
		return errNoImageGenerated
	} else if t.text != "" && time.Since(t.since) >= 9500*time.Millisecond {
		metrics.add("poll_final_text", 1)
		return imageTextReplyFailure(t.text)
	}
	metrics.add("poll_confirming", 1)
	return nil
}

// Only query tasks for a possible terminal turn, never on the normal image
// path. A failed, paginated or malformed response cannot establish absence.
func (c *UpstreamClient) imageTaskBlocker(ctx context.Context, cid string) string {
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	imageTimingFrom(ctx).add("poll_task_checks", 1)
	defer imageBreakdown(ctx, "poll_tasks_ms")()
	data, err := c.getJSON(probe, http.MethodGet, "/backend-api/tasks", map[string]string{"Accept": "application/json"}, nil)
	if err != nil || data["error"] != nil || probe.Err() != nil {
		return "poll_task_errors"
	}
	tasks, ok := data["tasks"].([]any)
	if !ok || (data["has_more"] != nil && data["has_more"] != false) ||
		strAny(data["next_cursor"], "") != "" || strAny(data["cursor"], "") != "" {
		return "poll_tasks_incomplete"
	}
	for _, raw := range tasks {
		task, _ := raw.(map[string]any)
		id, _ := task["conversation_id"].(string)
		original, _ := task["original_conversation_id"].(string)
		if strings.TrimSpace(id) == cid || strings.TrimSpace(original) == cid {
			return "poll_task_present"
		}
		if strings.TrimSpace(id) == "" && strings.TrimSpace(original) == "" {
			return "poll_tasks_incomplete"
		}
	}
	return ""
}

func imagePollText(msg map[string]any) (string, bool) {
	content, _ := msg["content"].(map[string]any)
	parts, valid := content["parts"].([]any)
	if content["content_type"] != "text" || !valid {
		return "", false
	}
	var lines []string
	for _, part := range parts {
		line, valid := part.(string)
		if !valid {
			return "", false
		}
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n"), true
}

func imagePollToolFailure(msg map[string]any) string {
	author, _ := msg["author"].(map[string]any)
	meta, _ := msg["metadata"].(map[string]any)
	if author["role"] != "tool" || msg["status"] != "finished_successfully" || meta["is_error"] != true {
		return ""
	}
	text, ok := imagePollText(msg)
	if !ok || !strings.Contains(strings.ToLower(strings.Join(strings.Fields(text), " ")), "we experienced an error when generating images") {
		return ""
	}
	return text
}

// Only a stopped assistant or an explicit image tool failure on the active
// branch qualifies. Return a fixed diagnostic key for inconclusive snapshots.
func completedImageTurn(conv map[string]any, requestID string) (imagePollTerminal, string) {
	var none imagePollTerminal
	if conv == nil || conv["error"] != nil {
		return none, "poll_invalid_response"
	}
	if strAny(conv["async_status"], "") != "" {
		return none, "poll_async"
	}
	mapping, _ := conv["mapping"].(map[string]any)
	node, _ := conv["current_node"].(string)
	leaf, _ := mapping[node].(map[string]any)
	msg, _ := leaf["message"].(map[string]any)
	if node == "" || msg == nil {
		return none, "poll_no_anchor"
	}
	children, valid := leaf["children"].([]any)
	if len(children) > 0 || (leaf["children"] != nil && !valid) || msg["status"] != "finished_successfully" {
		return none, "poll_unfinished"
	}
	// Match the nearest user, never a previous turn or a sibling. Bound the
	// traversal even if a broken snapshot contains a parent cycle.
	branch := make(map[string]bool)
	current := node
	for {
		entry, _ := mapping[current].(map[string]any)
		m, _ := entry["message"].(map[string]any)
		if m == nil || current == "" || branch[current] {
			return none, "poll_no_anchor"
		}
		if isUserMessage(m) {
			if requestID != "" && strAny(m["id"], current) != requestID {
				return none, "poll_wrong_turn"
			}
			break
		}
		branch[current] = true
		current, _ = entry["parent"].(string)
	}
	candidate := imagePollTerminal{node: node, version: strAny(conv["update_time"], "")}
	if failure := imagePollToolFailure(msg); requestID != "" && failure != "" {
		candidate.text, candidate.toolFailed = failure, true
	} else {
		author, _ := msg["author"].(map[string]any)
		meta, _ := msg["metadata"].(map[string]any)
		finish, _ := meta["finish_details"].(map[string]any)
		text, ok := imagePollText(msg)
		if author["role"] != "assistant" || msg["end_turn"] != true || meta["is_complete"] != true ||
			finish["type"] != "stop" || !ok || (text != "" && (msg["channel"] != "final" || msg["recipient"] != "all" || imageParametersOnly(text))) {
			return none, "poll_not_terminal"
		}
		candidate.text = text
		// Do not attribute an older error to a newer attempt in the same turn.
		parent, _ := mapping[strAny(leaf["parent"], "")].(map[string]any)
		previous, _ := parent["message"].(map[string]any)
		if failure := imagePollToolFailure(previous); requestID != "" && failure != "" {
			candidate.text, candidate.toolFailed = firstNonEmpty(text, failure), true
		}
	}
	// A pending sibling or preview can be published before current_node moves.
	for id, raw := range mapping {
		entry, _ := raw.(map[string]any)
		m, _ := entry["message"].(map[string]any)
		a, _ := m["author"].(map[string]any)
		if m == nil || a["role"] == "user" || a["role"] == "system" {
			continue
		}
		md, _ := m["metadata"].(map[string]any)
		if m["status"] != "finished_successfully" {
			return none, "poll_unfinished"
		}
		if strAny(md["async_task_type"], "") != "" || md["async_task_id"] != nil || md["image_gen_async"] == true || md["image_gen_delayed"] == true {
			return none, "poll_async"
		}
		if imagePreview(m) || hasImageAssetPointer(m) {
			return none, "poll_pending_asset"
		}
		// A historical invocation on this branch isn't an active task. Keep
		// siblings and empty turns conservative, even when the task list is empty.
		if (!branch[id] || requestID == "" || candidate.text == "") && (a["role"] == "tool" || imageTaskMetadata(md) || imageToolRecipient(strAny(m["recipient"], ""))) {
			return none, "poll_not_terminal"
		}
	}
	return candidate, ""
}
