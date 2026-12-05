package reportdata

import (
	"strings"
	"time"
	"unicode/utf8"
)

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func boundedFailureText(value string, limit int) string {
	value = strings.ToValidUTF8(value, "\ufffd")
	if len(value) <= limit {
		return value
	}
	end := limit
	for !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end]
}
