package axomonitor

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

var integerPattern = regexp.MustCompile(`-?\d+`)
var answerMarkerPattern = regexp.MustCompile(`(?i)(?:答案|answer|最少|至少|minimum|at least)[^\d\n]{0,10}?(-?\d+)`)

// Answer extraction follows Octopus: terse visible replies, explicit conclusion
// markers, then a terse last line. It never scans a raw response/usage envelope.
func iqAnswer(reply string) string {
	text := strings.TrimSpace(reply)
	lastNumber := func(text string) string {
		numbers := integerPattern.FindAllString(text, -1)
		if len(numbers) == 0 {
			return ""
		}
		return numbers[len(numbers)-1]
	}
	if utf8.RuneCountInString(text) <= 24 {
		if number := lastNumber(text); number != "" {
			return number
		}
		return text
	}
	if matches := answerMarkerPattern.FindAllStringSubmatch(text, -1); len(matches) > 0 {
		return matches[len(matches)-1][1]
	}
	lines := strings.Split(text, "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if len(lines) > 1 && utf8.RuneCountInString(last) <= 24 {
		if number := lastNumber(last); number != "" {
			return number
		}
	}
	return ""
}

// Match Octopus's score semantics: any visible integer equal to an integer
// answer passes; otherwise a case-insensitive substring passes. Transport OK
// remains independent from this score (a wrong answer is not a dead channel).
func gradeIQ(reply, expected string) bool {
	expected = strings.TrimSpace(expected)
	if value, err := strconv.ParseInt(expected, 10, 64); err == nil {
		for _, text := range integerPattern.FindAllString(reply, -1) {
			if number, err := strconv.ParseInt(text, 10, 64); err == nil && number == value {
				return true
			}
		}
		return false
	}
	return expected != "" && strings.Contains(strings.ToLower(reply), strings.ToLower(expected))
}
