package auth

import (
	"regexp"
	"strings"
)

// slugNonAlnum вырезает всё, что не разрешено ограничением workspaces_slug_format.
var slugNonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

// slugify приводит строку к виду, допустимому ограничением workspaces_slug_format
// (только строчные латинские буквы, цифры и дефис).
//
// Кириллица в названиях не транслитерируется: она вырезается, и slug может
// оказаться пустым — вызывающий код обязан подставить запасное значение.
func slugify(value string) string {
	lowered := strings.ToLower(strings.TrimSpace(value))
	replaced := slugNonAlnum.ReplaceAllString(lowered, "-")

	return truncate(strings.Trim(replaced, "-"), 63)
}

// truncate обрезает строку до maxLen байт, не оставляя висящего дефиса.
func truncate(value string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if len(value) <= maxLen {
		return strings.Trim(value, "-")
	}

	return strings.Trim(value[:maxLen], "-")
}
