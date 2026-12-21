package app

import (
	"errors"
	"regexp"
	"strings"
)

// An assistant's description of an error is not proof that a submission
// failed. The stream / conversation code independently establishes that.
type imageReplyKind string

const (
	replyText       imageReplyKind = "text"
	replyToolFailed imageReplyKind = "tool_failed"
	replyTechnical  imageReplyKind = "technical"
	replyPolicy     imageReplyKind = "policy"
	replyQuota      imageReplyKind = "quota"
	replyRate       imageReplyKind = "rate"
)

func (kind imageReplyKind) limit() bool { return kind == replyQuota || kind == replyRate }

func imageReplyOf(err error) imageReplyKind {
	var reply *imageTextReplyError
	if errors.As(err, &reply) {
		return reply.kind
	}
	return ""
}

func imageReplyPattern(patterns ...string) *regexp.Regexp {
	return regexp.MustCompile("(?i)" + strings.Join(patterns, "|"))
}

var (
	imagePolicyText = imageReplyPattern(
		`content[ _]policy`, `safety (?:policy|guardrails|guidelines)`, `usage policy`,
		`[内內]容(?:安全|政策)`, `安全政策`, `防[护護]限制`, `[违違]反.{0,12}政策`,
	)
	imageQuotaText = imageReplyPattern(
		`out of image (?:generation )?(?:credits|quota)`,
		`(?:hit|reached|exceeded) (?:your |the )?(?:daily |monthly )?image generation (?:limit|cap)`,
		`(?:[图圖][像片]|生[图圖]|套餐).{0,12}(?:配[额額]|[额額]度)(?:已)?(?:用完|耗[尽盡]|不足)`,
	)
	imageRateText = imageReplyPattern(
		`\brate_limit_exceeded\b`, `\brate[ -]?limited\b`, `\btoo many requests\b`, `generating images too quickly`,
		`(?:^|hit |reached |exceeded |due to |because of |triggered |there (?:is|was) )(?:a |the |your )?(?:image generation )?rate[ -]?limit\b`,
		`(?:^|[触觸][发發]了?|达到|達到|受到|由于|由於|超出|生成).{0,10}[频頻]率限制`,
		`(?:[请請]求|生成|操作).{0,8}(?:过于|過於|太)[频頻]繁`, `生成(?:[图圖][像片])?(?:太快|速度过快)`,
	)
	// Match reported failures, not a generic "try again" or a capability reply.
	imageTechnicalText = imageReplyPattern(
		`(?:^|[，。；！：,;:!]\s*|(?:遇到|遭遇|[发發]生|出[现現]|由于|由於|因[为為]?|存在)了?)`+
			`(?:一[个個些])?(?:暂时的|臨時的|临时的)?技[术術]性?(?:[错錯][误誤]|故障|[问問][题題])`,
		`(?:生[图圖]|[图圖][像片]生成)(?:工具|服[务務])(?:暂时|暫時|当前|目前)?(?:不可用|[异異]常|故障)`,
		`\b(?:encountered|experienced|ran into|due to|there (?:was|is)|there['’]s|because of) `+
			`(?:a |an |some )?(?:temporary )?technical (?:errors?|issues?|problems?|failures?|difficulties)\b`,
		`^technical (?:error|issue|failure)[.!: ]*$`, `\bimage generation (?:service|tool) is (?:temporarily )?(?:unavailable|down)\b`,
		`\bwe experienced an error when generating images\b`,
	)
	imageProgressText = imageReplyPattern(
		`(?:正在|仍在|还在|還在|已[经經]?开始).{0,14}(?:生成|[绘繪]制|渲染|[处處]理)`,
		`(?:[图圖][像片]|生[图圖]).{0,10}(?:生成中|排[队隊]中|[处處]理中)`,
		`(?:我[来來]|正在[为為]你).{0,16}(?:生成|[绘繪]制).{0,20}稍[等候]`,
		`(?:image|generation).{0,32}(?:being generated|in progress|processing|queued|still running)`,
		`(?:i['’]m|we['’]re) (?:still )?(?:generating|creating|rendering)`,
	)
)

func normalizedImageReply(message string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(message, "**", "")), " ")
}

func classifyImageReply(message string) imageReplyKind {
	text := normalizedImageReply(message)
	switch {
	case imagePolicyText.MatchString(text):
		return replyPolicy
	case imageRateText.MatchString(text):
		// "rate limit for image generation" also matches the old quota heuristic.
		return replyRate
	case isImageQuotaMessage(text), imageQuotaText.MatchString(text):
		return replyQuota
	case imageTechnicalText.MatchString(text) && !imageProgressText.MatchString(text) &&
		!strings.ContainsAny(text, "`{}“”\"") && !strings.Contains(text, "://"):
		return replyTechnical
	default:
		return replyText
	}
}
