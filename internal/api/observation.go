package api

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	nonObservation = regexp.MustCompile(`(?i)^(i|we|you|please|ignore|run|use|check|try|consider|next|status|summary|progress|currently)\b` +
		`|\b(should|must|might|probably|likely|perhaps|seems|appears|recommend)\b` +
		`|\b(is|are|was|were|been) (now )?(completed?|done|running|in progress|finished|pending|on track)\.?$`)
	// Preserve decimal points, percentages and separators; signs are attached
	// only when unary so ranges ("3–5", "3-5") and identifiers ("UTF-8") do
	// not synthesize negative numbers.
	terms = regexp.MustCompile(`(\pN+([.,:]\pN+)*|\.\pN+)([eE][+−-]?\pN+)?%?|\pL{4,}|\p{Lu}{2,}`)
)

// extractTerms splits text into lowercase lexical and numeric tokens,
// attaching a leading +, - or − only when it acts as a unary sign rather than
// a range separator or hyphen inside an identifier.
func extractTerms(s string) []string {
	idx := terms.FindAllStringIndex(s, -1)
	if len(idx) == 0 {
		return nil
	}
	out := make([]string, 0, len(idx))
	for _, span := range idx {
		tok := strings.ToLower(s[span[0]:span[1]])
		first, _ := utf8.DecodeRuneInString(tok)
		if !unicode.IsLetter(first) && span[0] > 0 {
			sign, size := utf8.DecodeLastRuneInString(s[:span[0]])
			if sign == '+' || sign == '-' || sign == '−' {
				before := span[0] - size
				unary := before == 0
				if !unary {
					prev, _ := utf8.DecodeLastRuneInString(s[:before])
					unary = unicode.IsSpace(prev) || strings.ContainsRune("([{,;:=<>", prev)
				}
				if unary {
					if sign == '−' {
						sign = '-'
					}
					tok = string(sign) + tok
				}
			}
		}
		out = append(out, tok)
	}
	return out
}

// SupportsObservation verifies a short, single-line observation against
// the sources it names, at both the worker and the publication boundary.
// A lexical check can reject unsupported numbers, not prove the meaning.
func (job *SummaryJob) SupportsObservation(text string, refs []int) bool {
	if len(refs) == 0 || len(refs) > len(job.Inputs) || !utf8.ValidString(text) ||
		strings.IndexFunc(text, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) >= 0 {
		return false
	}
	first, _ := utf8.DecodeRuneInString(text)
	if !unicode.IsLetter(first) && !unicode.IsDigit(first) || utf8.RuneCountInString(text) > SummaryTextLimit ||
		len(strings.Fields(text)) < 4 || strings.ContainsAny(text, "<>`|{}[];!?…") || strings.Contains(text, ". ") ||
		strings.Contains(text, "...") || strings.Contains(text, "://") || nonObservation.MatchString(text) ||
		strings.EqualFold(strings.TrimSuffix(text, "."), strings.TrimSuffix(job.Previous, ".")) {
		return false
	}
	// Every citation must share concrete language or numbers. Only the
	// cited event and excerpt count, never titles, indices or prior output.
	matched := make(map[string]bool)
	for _, word := range extractTerms(text) {
		switch word {
		case "that", "this", "from", "with", "were", "have", "they", "their", "after", "while", "than", "both", "agent", "agents":
			continue
		}
		matched[word] = false
	}
	for i, ref := range refs {
		if ref < 1 || ref > len(job.Inputs) || slices.Contains(refs[:i], ref) {
			return false
		}
		in := job.Inputs[ref-1]
		supported := false
		for _, word := range extractTerms(in.Event + " " + in.Excerpt) {
			if _, ok := matched[word]; ok {
				matched[word], supported = true, true
			}
		}
		if !supported {
			return false
		}
	}
	count, hasSubject := 0, false
	for term, found := range matched {
		first, _ := utf8.DecodeRuneInString(term)
		if found {
			count++
			hasSubject = hasSubject || unicode.IsLetter(first)
		} else if !unicode.IsLetter(first) {
			return false
		}
	}
	if count < 2 || !hasSubject {
		return false
	}
	return true
}
