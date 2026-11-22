package main

import (
	"regexp"
	"strings"

	"golang.org/x/net/idna"
)

// hostLike matches host names (or parts of URLs and host:port) with
// punycode labels.
var hostLike = regexp.MustCompile(`[A-Za-z0-9.-]*[xX][nN]--[A-Za-z0-9.-]*`)

// human turns punycode names in s into Unicode, e.g. xn----8sbiwom.xn--p1ai
// into мой-га.рф. Anything that does not decode is left as it is.
func human(s string) string {
	if !strings.Contains(strings.ToLower(s), "xn--") {
		return s
	}
	return hostLike.ReplaceAllStringFunc(s, func(h string) string {
		trimmed := strings.Trim(h, ".-")
		u, err := idna.Punycode.ToUnicode(trimmed)
		if err != nil || u == trimmed {
			return h
		}
		return strings.Replace(h, trimmed, u, 1)
	})
}

// txt prepares a label or annotation value for message text.
func txt(s string) string { return esc(human(s)) }
