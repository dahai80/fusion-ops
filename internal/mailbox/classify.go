package mailbox

import "strings"

// Classify tags a ticket from rules only (issue #23 req 3 — model assist is
// a later pass). Returns any of: spam, abuse, sales, bug. An empty result
// means a plain inquiry (no tag).
func Classify(subject, body string) []string {
	text := strings.ToLower(subject + "\n" + body)
	var tags []string
	if looksSpam(text) {
		return []string{"spam"}
	}
	if containsAny(text, []string{"攻击", "渗透", "exploit", "ddos", "漏洞利用", "getshell"}) {
		tags = append(tags, "abuse")
	}
	if containsAny(text, []string{"购买", "报价", "价格", "多少钱", "合作", "采购", "price", "quote", "purchase", "pricing"}) {
		tags = append(tags, "sales")
	}
	if containsAny(text, []string{"bug", "报错", "错误", "崩溃", "crash", "异常", "500", "故障", "exception"}) {
		tags = append(tags, "bug")
	}
	return tags
}

var spamHints = []string{
	"unsubscribe", "退订", "优惠", "促销", "中奖", "彩票", "casino", "viagra",
	"贷款", "代开发票", "刷单", "兼职日结", "click here", "limited offer", "免费领取",
}

func looksSpam(text string) bool {
	hits := 0
	for _, h := range spamHints {
		if strings.Contains(text, h) {
			hits++
			if hits >= 2 {
				return true
			}
		}
	}
	return false
}

func containsAny(text string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(text, n) {
			return true
		}
	}
	return false
}
