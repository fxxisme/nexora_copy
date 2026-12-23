package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"crypto/sha256"
	"fmt"
	"html"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func waitForRegisterCode(ctx context.Context, mailbox *registerMailbox, timeoutSeconds, intervalSeconds int, fetch func() ([]map[string]any, error)) (string, error) {
	if timeoutSeconds <= 0 {
		timeoutSeconds = 30
	}
	if intervalSeconds <= 0 {
		intervalSeconds = 2
	}
	deadline := time.Now().Add(time.Duration(timeoutSeconds) * time.Second)
	interval := time.Duration(intervalSeconds) * time.Second
	lastCount := 0
	lastSkipped := 0
	lastContent := 0
	lastErr := ""
	waitError := func(cause error) error {
		parts := []string{fmt.Sprintf("最近轮询邮件%d封", lastCount)}
		if lastSkipped > 0 {
			parts = append(parts, fmt.Sprintf("跳过旧邮件%d封", lastSkipped))
		}
		parts = append(parts, fmt.Sprintf("有内容邮件%d封", lastContent))
		if lastErr != "" {
			parts = append(parts, "最近错误: "+lastErr)
		}
		if cause != nil {
			return fmt.Errorf("等待邮箱验证码中断（%s）: %w", strings.Join(parts, "，"), cause)
		}
		return fmt.Errorf("等待注册验证码超时（%s）", strings.Join(parts, "，"))
	}
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return "", waitError(err)
		}
		items, err := fetch()
		if err == nil {
			lastErr = ""
			lastCount = len(items)
			lastSkipped = 0
			lastContent = 0
			seenRefs := mailboxSeenCodeRefs(mailbox)
			for _, item := range items {
				if messageBeforeCodeBoundary(mailbox, item) {
					lastSkipped++
					continue
				}
				ref := messageTrackingRef(item)
				if ref != "" && seenRefs[ref] {
					continue
				}
				if registerMessageHasContent(item) {
					lastContent++
				}
				if code := extractRegisterCode(item); code != "" {
					mailboxRememberCodeRef(mailbox, ref)
					return code, nil
				}
				if ref != "" {
					seenRefs[ref] = true
				}
			}
		} else {
			lastErr = err.Error()
		}
		if !sleepContext(ctx, interval) {
			return "", waitError(ctx.Err())
		}
	}
	return "", waitError(nil)
}

func unwrapDataEnvelope(v any) any {
	if m, ok := v.(map[string]any); ok {
		if data, exists := m["data"]; exists {
			return data
		}
	}
	return v
}

func duckMailItems(data any) []map[string]any {
	data = unwrapDataEnvelope(data)
	if arr, ok := data.([]any); ok {
		return mapsFromAnySlice(arr)
	}
	if m, ok := data.(map[string]any); ok {
		for _, key := range []string{"hydra:member", "member", "data", "messages", "emails"} {
			if arr, ok := m[key].([]any); ok {
				return mapsFromAnySlice(arr)
			}
		}
	}
	return nil
}

func genericMailItems(data any) []map[string]any {
	data = unwrapDataEnvelope(data)
	if arr, ok := data.([]any); ok {
		return mapsFromAnySlice(arr)
	}
	if m, ok := data.(map[string]any); ok {
		for _, key := range []string{"emails", "messages", "items", "value", "results", "data"} {
			if arr, ok := m[key].([]any); ok {
				return mapsFromAnySlice(arr)
			}
		}
	}
	return nil
}

func mapsFromAnySlice(items []any) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func latestMailItem(items []map[string]any) map[string]any {
	if len(items) == 0 {
		return nil
	}
	best := items[0]
	bestTime := mailItemTimestamp(best)
	for _, item := range items[1:] {
		ts := mailItemTimestamp(item)
		if ts.After(bestTime) || (ts.Equal(bestTime) && strAny(item["id"], "") > strAny(best["id"], "")) {
			best = item
			bestTime = ts
		}
	}
	return best
}

func mailItemTimestamp(item map[string]any) time.Time {
	if item == nil {
		return time.Time{}
	}
	for _, key := range []string{"timestamp", "created_at", "createdAt", "received_at", "receivedAt", "date"} {
		raw := strings.TrimSpace(strAny(item[key], ""))
		if raw == "" {
			continue
		}
		if f, err := strconv.ParseFloat(raw, 64); err == nil {
			if f > 1000000000000 {
				return time.UnixMilli(int64(f))
			}
			if f > 1000000000 {
				return time.Unix(int64(f), 0)
			}
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
			if ts, err := time.Parse(layout, raw); err == nil {
				return ts
			}
		}
	}
	return time.Time{}
}

func normalizeGenericMailMessage(item map[string]any) map[string]any {
	if item == nil {
		return nil
	}
	textContent := firstNonEmpty(
		strAny(item["text_content"], ""),
		strAny(item["text"], ""),
		strAny(item["body"], ""),
		strAny(item["content"], ""),
		strAny(item["bodyPreview"], ""),
	)
	htmlContent := firstNonEmpty(
		strAny(item["html_content"], ""),
		strAny(item["html"], ""),
		strAny(item["html_body"], ""),
		strAny(item["body_html"], ""),
	)
	if htmlContent == "" {
		if body, ok := item["body"].(map[string]any); ok {
			content := strAny(body["content"], "")
			if strings.EqualFold(strAny(body["contentType"], ""), "html") {
				htmlContent = content
			} else if textContent == "" {
				textContent = content
			}
		}
	}
	if arr, ok := item["html"].([]any); ok {
		parts := make([]string, 0, len(arr))
		for _, part := range arr {
			parts = append(parts, strAny(part, ""))
		}
		htmlContent = strings.Join(parts, "")
	}
	rawText := strAny(item["raw"], "")
	if rawText != "" {
		rawSubject, rawSender, rawPlain, rawHTML := parseRawRegisterMail(rawText)
		textContent = firstNonEmpty(textContent, rawPlain)
		htmlContent = firstNonEmpty(htmlContent, rawHTML)
		itemSubject := firstNonEmpty(strAny(item["subject"], ""), rawSubject)
		itemSender := firstNonEmpty(strAny(item["from_address"], ""), strAny(item["sender"], ""), rawSender)
		return map[string]any{
			"provider":     strAny(item["provider"], ""),
			"mailbox":      firstNonEmpty(strAny(item["mailbox"], ""), strAny(item["address"], ""), strAny(item["email"], "")),
			"message_id":   firstNonEmpty(strAny(item["message_id"], ""), strAny(item["id"], ""), strAny(item["_id"], ""), strAny(item["token"], "")),
			"subject":      itemSubject,
			"sender":       itemSender,
			"text_content": textContent,
			"html_content": htmlContent,
			"received_at":  firstNonEmpty(strAny(item["created_at"], ""), strAny(item["createdAt"], ""), strAny(item["received_at"], ""), strAny(item["receivedAt"], ""), strAny(item["date"], ""), strAny(item["timestamp"], "")),
			"raw":          item,
		}
	}
	sender := firstNonEmpty(strAny(item["from_address"], ""), strAny(item["sender"], ""), strAny(item["from"], ""))
	if senderMap, ok := item["from"].(map[string]any); ok {
		sender = firstNonEmpty(strAny(senderMap["address"], ""), strAny(senderMap["email"], ""), strAny(senderMap["name"], ""), sender)
	}
	return map[string]any{
		"provider":     strAny(item["provider"], ""),
		"mailbox":      firstNonEmpty(strAny(item["mailbox"], ""), strAny(item["address"], ""), strAny(item["email"], "")),
		"message_id":   firstNonEmpty(strAny(item["message_id"], ""), strAny(item["id"], ""), strAny(item["_id"], ""), strAny(item["token"], "")),
		"subject":      strAny(item["subject"], ""),
		"sender":       sender,
		"text_content": textContent,
		"html_content": htmlContent,
		"received_at":  firstNonEmpty(strAny(item["created_at"], ""), strAny(item["createdAt"], ""), strAny(item["received_at"], ""), strAny(item["receivedAt"], ""), strAny(item["date"], ""), strAny(item["timestamp"], "")),
		"raw":          item,
	}
}

func parseRawRegisterMail(rawText string) (subject, sender, textContent, htmlContent string) {
	rawText = strings.TrimSpace(rawText)
	if rawText == "" {
		return "", "", "", ""
	}
	msg, err := mail.ReadMessage(strings.NewReader(rawText))
	if err != nil {
		return "", "", rawRegisterBody(rawText), ""
	}
	decoder := &mime.WordDecoder{}
	if decoded, err := decoder.DecodeHeader(msg.Header.Get("Subject")); err == nil {
		subject = decoded
	} else {
		subject = msg.Header.Get("Subject")
	}
	if decoded, err := decoder.DecodeHeader(msg.Header.Get("From")); err == nil {
		sender = decoded
	} else {
		sender = msg.Header.Get("From")
	}
	mediaType, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		mediaType, params = "text/plain", nil
	}
	decode := func(reader io.Reader, encoding string) string {
		data, err := io.ReadAll(io.LimitReader(reader, 2<<20))
		if err != nil || len(data) == 0 {
			return ""
		}
		switch strings.ToLower(strings.TrimSpace(encoding)) {
		case "quoted-printable":
			decoded, err := io.ReadAll(io.LimitReader(quotedprintable.NewReader(bytes.NewReader(data)), 2<<20))
			if err == nil {
				return string(decoded)
			}
		case "base64":
			clean := strings.Map(func(r rune) rune {
				if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
					return -1
				}
				return r
			}, string(data))
			if decoded, err := base64.StdEncoding.DecodeString(clean); err == nil {
				return string(decoded)
			}
		}
		return string(data)
	}
	if strings.HasPrefix(strings.ToLower(mediaType), "multipart/") && params["boundary"] != "" {
		reader := multipart.NewReader(msg.Body, params["boundary"])
		for {
			part, err := reader.NextPart()
			if err != nil {
				break
			}
			partType, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
			content := decode(part, part.Header.Get("Content-Transfer-Encoding"))
			if strings.EqualFold(partType, "text/html") {
				htmlContent = content
			} else if strings.EqualFold(partType, "text/plain") && textContent == "" {
				textContent = content
			}
		}
	} else {
		content := decode(msg.Body, msg.Header.Get("Content-Transfer-Encoding"))
		if strings.EqualFold(mediaType, "text/html") {
			htmlContent = content
		} else {
			textContent = content
		}
	}
	if textContent == "" && htmlContent == "" {
		textContent = rawRegisterBody(rawText)
	}
	return subject, sender, textContent, htmlContent
}

func rawRegisterBody(rawText string) string {
	parts := strings.SplitN(rawText, "\r\n\r\n", 2)
	if len(parts) < 2 {
		parts = strings.SplitN(rawText, "\n\n", 2)
	}
	if len(parts) == 2 {
		return parts[1]
	}
	return rawText
}

func normalizeInbucketMessage(summary, detail map[string]any) map[string]any {
	body := map[string]any{}
	if m, ok := detail["body"].(map[string]any); ok {
		body = m
	}
	header := map[string]any{}
	if m, ok := detail["header"].(map[string]any); ok {
		header = m
	}
	return map[string]any{
		"subject":      firstNonEmpty(strAny(detail["subject"], ""), strAny(summary["subject"], "")),
		"sender":       firstNonEmpty(strAny(detail["from"], ""), strAny(summary["from"], "")),
		"text_content": strAny(body["text"], ""),
		"html_content": strAny(body["html"], ""),
		"received_at":  firstNonEmpty(strAny(detail["date"], ""), strAny(summary["date"], "")),
		"to":           header["To"],
		"raw":          detail,
	}
}

func messageMatchesEmail(message map[string]any, address string) bool {
	address = strings.ToLower(strings.TrimSpace(address))
	if address == "" {
		return true
	}
	candidates := []string{
		strAny(message["mailbox"], ""),
		strAny(message["address"], ""),
		strAny(message["email"], ""),
		strAny(message["to"], ""),
		strAny(message["toEmail"], ""),
		strAny(message["mailTo"], ""),
		strAny(message["recipient"], ""),
		strAny(message["raw"], ""),
	}
	for _, key := range []string{"headers", "header"} {
		if m, ok := message[key].(map[string]any); ok {
			candidates = append(candidates, strAny(m["To"], ""), strAny(m["to"], ""))
		}
	}
	for _, candidate := range candidates {
		if strings.Contains(strings.ToLower(candidate), address) {
			return true
		}
	}
	return false
}

func messageBeforeCodeBoundary(mailbox *registerMailbox, message map[string]any) bool {
	if mailbox == nil || mailbox.CodeNotBefore.IsZero() || message == nil {
		return false
	}
	ts := mailItemTimestamp(message)
	if ts.IsZero() {
		if raw, ok := message["raw"].(map[string]any); ok {
			ts = mailItemTimestamp(raw)
		}
	}
	if ts.IsZero() {
		return false
	}
	return ts.Before(mailbox.CodeNotBefore)
}

func parseRawRecipient(rawText string) string {
	rawText = strings.TrimSpace(rawText)
	if rawText == "" {
		return ""
	}
	re := regexp.MustCompile(`(?im)^To:\s*(.+?)$`)
	matches := re.FindStringSubmatch(rawText)
	if len(matches) < 2 {
		return ""
	}
	value := strings.TrimSpace(matches[1])
	value = regexp.MustCompile(`\s*<[^>]*>`).ReplaceAllString(value, "")
	return strings.ToLower(strings.TrimSpace(value))
}

func extractMessageItems(data map[string]any) []any {
	for _, key := range []string{"emails", "messages", "value", "results", "data"} {
		if items, ok := data[key].([]any); ok {
			return items
		}
	}
	return nil
}

var registerCodeStyledRegex = regexp.MustCompile(`(?is)background-color:\s*#F3F3F3[^>]*>[\s\S]*?(\d{6})[\s\S]*?</p>`)

var registerCodeContextRegex = regexp.MustCompile(`(?is)(?:verification\s+code\s+to\s+continue|输入此临时验证码以继续|临时验证码以继续)[\s\S]{0,500}?(\d{6})`)

var registerCodePhraseRegex = regexp.MustCompile(`(?i)(?:Verification code|code is|代码为|验证码)[:\s]*(\d{6})`)

var registerCodeFallbackRegex = regexp.MustCompile(`(?s)>\s*(\d{6})\s*<|\b(\d{6})\b`)

func extractRegisterCode(message any) string {
	msg, _ := message.(map[string]any)
	if msg == nil {
		return ""
	}
	content := html.UnescapeString(strings.Join([]string{
		strAny(msg["subject"], ""),
		strAny(msg["text_content"], ""),
		strAny(msg["html_content"], ""),
	}, "\n"))
	if content == "" {
		return ""
	}
	if match := registerCodeStyledRegex.FindStringSubmatch(content); len(match) > 1 && match[1] != "177010" {
		return match[1]
	}
	if match := registerCodeContextRegex.FindStringSubmatch(content); len(match) > 1 && match[1] != "177010" {
		return match[1]
	}
	if match := registerCodePhraseRegex.FindStringSubmatch(content); len(match) > 1 && match[1] != "177010" {
		return match[1]
	}
	matches := registerCodeFallbackRegex.FindAllStringSubmatchIndex(content, -1)
	for _, match := range matches {
		for i := 2; i+1 < len(match); i += 2 {
			start, end := match[i], match[i+1]
			if start < 0 || end < 0 {
				continue
			}
			value := content[start:end]
			if value == "" || value == "177010" {
				continue
			}
			if start > 0 {
				prev := content[start-1]
				if prev == '#' || prev == '&' {
					continue
				}
			}
			return value
		}
	}
	return ""
}

func registerMessageHasContent(message map[string]any) bool {
	if message == nil {
		return false
	}
	return strings.TrimSpace(strings.Join([]string{
		strAny(message["subject"], ""),
		strAny(message["sender"], ""),
		strAny(message["text_content"], ""),
		strAny(message["html_content"], ""),
	}, "\n")) != ""
}

func messageTrackingRef(message map[string]any) string {
	if message == nil {
		return ""
	}
	provider := strings.TrimSpace(strAny(message["provider"], ""))
	mailbox := strings.TrimSpace(strAny(message["mailbox"], ""))
	messageID := strings.TrimSpace(strAny(message["message_id"], ""))
	if messageID != "" {
		return "id:" + provider + ":" + mailbox + ":" + messageID
	}
	receivedAt := strings.TrimSpace(strAny(message["received_at"], ""))
	content := strings.Join([]string{
		strAny(message["subject"], ""),
		strAny(message["sender"], ""),
		strAny(message["text_content"], ""),
		strAny(message["html_content"], ""),
	}, "\n")
	if strings.TrimSpace(content) == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(content))
	return fmt.Sprintf("content:%s:%s:%s:%x", provider, mailbox, receivedAt, sum[:])
}

func mailboxSeenCodeRefs(mailbox *registerMailbox) map[string]bool {
	if mailbox == nil {
		return map[string]bool{}
	}
	if mailbox.Extra == nil {
		mailbox.Extra = map[string]any{}
	}
	if seen, ok := mailbox.Extra["_seen_code_message_refs"].(map[string]bool); ok {
		return seen
	}
	seen := map[string]bool{}
	if arr, ok := mailbox.Extra["_seen_code_message_refs"].([]string); ok {
		for _, item := range arr {
			if strings.TrimSpace(item) != "" {
				seen[item] = true
			}
		}
	}
	mailbox.Extra["_seen_code_message_refs"] = seen
	return seen
}

func mailboxRememberCodeRef(mailbox *registerMailbox, ref string) {
	ref = strings.TrimSpace(ref)
	if mailbox == nil || ref == "" {
		return
	}
	seen := mailboxSeenCodeRefs(mailbox)
	seen[ref] = true
}

func normalizeStringList(v any) []string {
	if arr, ok := v.([]any); ok {
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			if s := strings.TrimSpace(strAny(item, "")); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	if arr, ok := v.([]string); ok {
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	s := strings.TrimSpace(strAny(v, ""))
	if s == "" {
		return nil
	}
	return []string{s}
}
