package app

import (
	"context"
	"errors"
	"slices"
	"time"
)

// Newest first. Never cross the user boundary or mix a sibling into a known branch.
func imageTurnMessages(conv map[string]any) []map[string]any {
	mapping, _ := conv["mapping"].(map[string]any)
	current := strAny(conv["current_node"], "")
	var messages []map[string]any
	if mapping[current] != nil && current != "" {
		seen := map[string]bool{}
		for current != "" && !seen[current] {
			seen[current] = true
			node, _ := mapping[current].(map[string]any)
			msg, _ := node["message"].(map[string]any)
			if isUserMessage(msg) {
				return messages
			}
			if msg != nil {
				messages = append(messages, msg)
			}
			current = strAny(node["parent"], "")
		}
		return messages
	}
	if list, _ := conv["messages"].([]any); len(list) > 0 {
		for i := len(list) - 1; i >= 0; i-- {
			msg, _ := list[i].(map[string]any)
			if isUserMessage(msg) {
				break
			}
			if msg != nil {
				messages = append(messages, msg)
			}
		}
		return messages
	}
	keys := make([]string, 0, len(mapping))
	for k := range mapping {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		node, _ := mapping[k].(map[string]any)
		msg, _ := node["message"].(map[string]any)
		if msg != nil {
			messages = append(messages, msg)
		}
	}
	slices.SortStableFunc(messages, func(a, b map[string]any) int {
		ta, _ := a["create_time"].(float64)
		tb, _ := b["create_time"].(float64)
		if ta > tb {
			return -1
		}
		if ta < tb {
			return 1
		}
		return 0
	})
	for i, msg := range messages {
		if isUserMessage(msg) && msg["create_time"] != nil {
			return messages[:i]
		}
	}
	return messages
}

func imagePreview(m map[string]any) bool {
	meta, _ := m["metadata"].(map[string]any)
	return m["is_preview"] == true || meta["is_preview"] == true
}

func excludedImageAsset(m map[string]any) bool {
	meta, _ := m["metadata"].(map[string]any)
	return imagePreview(m) || meta["generation"] == false || m["generation"] == false
}

// SSE patches can carry previews beside real outputs. Filter just the marked
// subtrees before scanning for IDs, preserving the original event for text,
// status and moderation processing.
func generatedImagePayload(value any) any {
	switch v := value.(type) {
	case map[string]any:
		if excludedImageAsset(v) {
			return nil
		}
		out := make(map[string]any, len(v))
		for key, child := range v {
			out[key] = generatedImagePayload(child)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = generatedImagePayload(child)
		}
		return out
	default:
		return value
	}
}

// Prefer explicit generated assets. Only use loose legacy matches when the
// message contains no structured pointers, so preview metadata cannot leak back in.
func turnImageIDs(messages []map[string]any) ([]string, []string) {
	var files, attachments, looseFiles, looseAttachments []string
	for _, msg := range messages {
		status := strAny(msg["status"], "")
		if isUserMessage(msg) || excludedImageAsset(msg) || status != "" && status != "finished_successfully" {
			continue
		}
		if otherImageTask(msg) {
			continue
		}
		if !isFallbackImageResultMessage(msg) && !looksLikeImageResultMessage(msg) {
			continue
		}
		content, _ := msg["content"].(map[string]any)
		if excludedImageAsset(content) {
			continue
		}
		parts, _ := content["parts"].([]any)
		structured := false
		for _, part := range parts {
			asset, _ := part.(map[string]any)
			if strAny(asset["asset_pointer"], "") == "" {
				continue
			}
			structured = true
			meta, _ := asset["metadata"].(map[string]any)
			if excludedImageAsset(asset) {
				continue
			}
			f, a := imageIDsFromPayload(map[string]any{"asset_pointer": asset["asset_pointer"]})
			if meta["generation"] != nil || isPythonImageToolMessage(msg) {
				files = append(files, f...)
				attachments = append(attachments, a...)
			} else {
				looseFiles = append(looseFiles, f...)
				looseAttachments = append(looseAttachments, a...)
			}
		}
		if !structured {
			f, a := imageIDsFromPayload(generatedImagePayload(msg))
			looseFiles = append(looseFiles, f...)
			looseAttachments = append(looseAttachments, a...)
		}
	}
	return unique(append(files, looseFiles...)), unique(append(attachments, looseAttachments...))
}

func extractToolIDs(conv map[string]any) ([]string, []string) {
	return turnImageIDs(imageTurnMessages(conv))
}

func otherImageTask(msg map[string]any) bool {
	meta, _ := msg["metadata"].(map[string]any)
	task := strAny(meta["async_task_type"], "")
	return task != "" && task != "image_gen"
}

// Some Web tool messages carry a structured output but omit async_task_type.
// Never infer an image from unmarked prose or a different kind of task.
func imageGenerationOutput(msg map[string]any) bool {
	author, _ := msg["author"].(map[string]any)
	meta, _ := msg["metadata"].(map[string]any)
	content, _ := msg["content"].(map[string]any)
	if meta["async_task_type"] == "image_gen" {
		return author["role"] == "tool" || author["role"] == "assistant" && content["content_type"] == "multimodal_text"
	}
	return author["role"] == "tool" && !otherImageTask(msg) && content["content_type"] == "multimodal_text" && hasImageAssetPointer(content["parts"])
}

// Prefer files to attachments. Retain both routes for the same asset.
type imagePointer struct {
	id         string
	attachment bool
}

func imagePointers(files, attachments []string) []imagePointer {
	pointers := make([]imagePointer, 0, len(files)+len(attachments))
	for _, id := range files {
		pointers = append(pointers, imagePointer{id: id})
	}
	for _, id := range attachments {
		pointers = append(pointers, imagePointer{id: id, attachment: true})
	}
	return pointers
}

func (p imagePointer) resolve(ctx context.Context, c *UpstreamClient, cid string) ([]string, error) {
	defer imageStage(ctx, "resolve_ms")()
	if p.attachment {
		return c.resolveImageURLs(ctx, cid, nil, []string{p.id})
	}
	return c.resolveImageURLs(ctx, cid, []string{p.id}, nil)
}

var errImageURLNotReady = errors.New("image download URL not ready")

// A rejected signed asset URL belongs to the storage service, not to the
// account. Ask for a fresh URL once, using the exact same result pointer.
func staleImageURL(err error) bool {
	var status *imageDownloadStatusError
	return isImageDeliveryFailure(err) && errors.As(err, &status) &&
		(status.StatusCode == 401 || status.StatusCode == 403 || status.StatusCode == 404 || status.StatusCode == 410)
}

func (c *UpstreamClient) fetchGeneratedImage(ctx context.Context, resolve func() (string, error), refresh bool) ([]byte, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		u, err := resolve()
		if err != nil {
			return nil, err
		}
		end := imageStage(ctx, "download_ms")
		data, err := c.download(ctx, u)
		end()
		err = imageDownloadFailure(u, err)
		if !refresh || !staleImageURL(err) {
			return data, err
		}
		imageTimingFrom(ctx).add("download_url_refreshes", 1)
		refresh = false
	}
}

func imageURLNotReady(err error) bool {
	var status *upstreamStatusError
	return errors.Is(err, errImageURLNotReady) || errors.As(err, &status) && status.StatusCode == 404
}

// SSE and result lookup have separate budgets. Rechecking an unavailable URL
// must not restart the lookup budget or submit another generation request.
func (c *UpstreamClient) downloadTurnImage(ctx context.Context, cid, message string, state *upstreamConversationState, opts imageGenerationOptions, inputs []string, early *sseImageDownload, streamEnd time.Time) ([]byte, int, error) {
	opts = normalizeImageGenerationOptions(opts)
	deadline := streamEnd.Add(opts.Timeout)
	direct := len(state.FileIDs)+len(state.SedimentIDs) > 0
	files, attachments, err := c.imageIDsAfterSSE(ctx, cid, message, state, state.FileIDs, state.SedimentIDs, opts, inputs...)
	for err == nil && len(files)+len(attachments) > 0 {
		count := len(unique(append(slices.Clone(files), attachments...)))
		data, fetchErr := c.downloadFirstImage(ctx, cid, files, attachments, deadline, early)
		early = nil // A poll must always retry with fresh URLs.
		if fetchErr == nil && len(data) > 0 && direct {
			imageTimingFrom(ctx).add("sse_direct_hits", 1)
		}
		if cid == "" || !imageURLNotReady(fetchErr) {
			return data, count, imageDeadline(fetchErr, "image_download_timeout", "下载生成图片")
		}
		if direct {
			imageTimingFrom(ctx).add("sse_resolve_fallbacks", 1)
			direct = false
		} else {
			// A published ID can precede its downloadable object by several polls.
			opts.PollInitialWait = opts.PollInterval
		}
		opts.Timeout = time.Until(deadline)
		if opts.Timeout <= 0 {
			return nil, count, imageDeadline(context.DeadlineExceeded, "image_poll_timeout", "查询生图结果")
		}
		files, attachments, err = c.pollTurnImageIDs(ctx, cid, opts, inputs, files, attachments)
	}
	return nil, 0, imageDeadline(err, "image_poll_timeout", "查询生图结果")
}

// Each pool slot contributes one result. Resolve the next candidate only if
// the previous one failed. Downloading the bytes has its own transport timeout.
func (c *UpstreamClient) downloadFirstImage(ctx context.Context, cid string, files, attachments []string, deadline time.Time, early *sseImageDownload) ([]byte, error) {
	resolveCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var firstErr error
	for _, pointer := range imagePointers(files, attachments) {
		validate := false
		refresh := true
		if early != nil && pointer == early.pointer {
			data, err := early.join(ctx, resolveCtx)
			if err == nil || ctx.Err() != nil || resolveCtx.Err() != nil {
				return data, err
			}
			if staleImageURL(err) {
				imageTimingFrom(ctx).add("download_url_refreshes", 1)
				refresh = false
			} else if !early.retryAfterStream() {
				firstErr = err
				continue
			}
			validate = errors.Is(err, errSSEImageInvalid)
		}
		if err := resolveCtx.Err(); err != nil {
			return nil, imageDeadline(err, "image_poll_timeout", "查询生图结果")
		}
		data, err := c.fetchGeneratedImage(ctx, func() (string, error) {
			urls, err := pointer.resolve(resolveCtx, c, cid)
			if resolveCtx.Err() != nil {
				return "", imageDeadline(resolveCtx.Err(), "image_poll_timeout", "查询生图结果")
			}
			if err != nil {
				return "", err
			}
			if len(urls) == 0 {
				return "", errImageURLNotReady
			}
			return urls[0], nil
		}, refresh)
		if err == nil && validate {
			err = validateSSEImage(ctx, data)
		}
		if err == nil {
			return data, nil
		}
		// An actual download failure or permanent rejection must not become
		// a polling loop just because a different candidate was not ready.
		if firstErr == nil || imageURLNotReady(firstErr) && err != nil && !imageURLNotReady(err) {
			firstErr = err
		}
	}
	return nil, firstErr
}
