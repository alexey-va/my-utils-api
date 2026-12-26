package businessbot

import (
	"html"
	"regexp"
	"strings"
)

var (
	answerBold   = regexp.MustCompile(`(?m)(^|[\p{Zs}\t(«])\*\*([^*\r\n]+)\*\*`)
	answerNote   = regexp.MustCompile(`(?m)^\*([^*\r\n]+)\*$`)
	answerRubles = regexp.MustCompile(`(?m)((?:^|[\p{Zs}\t(«*])[+−-]?)(\d{1,3}(?:\p{Zs}\d{3})+|\d+)([,.]\d{2})?\p{Zs}*₽`)
)

// Only paired emphasis on one line can introduce Telegram markup.
func answerHTML(text string) string {
	text = strings.ReplaceAll(strings.TrimSpace(text), "\r\n", "\n")
	text = answerRubles.ReplaceAllStringFunc(text, func(amount string) string {
		parts := answerRubles.FindStringSubmatch(amount)
		digits := strings.Join(strings.Fields(parts[2]), "")
		cents := strings.ReplaceAll(parts[3], ".", ",")
		return parts[1] + groupRubles(digits) + strings.TrimSuffix(cents, ",00") + "\u00a0₽"
	})
	text = html.EscapeString(text)
	text = answerNote.ReplaceAllString(text, "<i>$1</i>")
	return answerBold.ReplaceAllString(text, "$1<b>$2</b>")
}
