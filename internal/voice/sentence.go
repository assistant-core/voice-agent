package voice

import (
	"strings"
	"unicode"
)

const (
	// Shorter sentences are joined to the next one: alone they sound clipped.
	minSentence = 10
	// Past these lengths a comma is a good enough place to breathe. The first
	// sentence breaks sooner, because the user is waiting for it.
	firstClause = 40
	longClause  = 160
)

// sentenceSplitter cuts streamed text into pieces to speak.
type sentenceSplitter struct {
	text  []rune
	later bool // the first piece is out
}

// push adds text and returns the pieces that are complete.
func (s *sentenceSplitter) push(delta string) []string {
	s.text = append(s.text, []rune(delta)...)
	var pieces []string
	for {
		end := s.boundary()
		if end == 0 {
			return pieces
		}
		if piece := strings.TrimSpace(string(s.text[:end])); piece != "" {
			pieces = append(pieces, piece)
			s.later = true
		}
		s.text = append([]rune(nil), s.text[end:]...)
	}
}

// flush returns what is left at the end of the reply.
func (s *sentenceSplitter) flush() string {
	rest := strings.TrimSpace(string(s.text))
	s.text = nil
	return rest
}

// boundary is the length of the first complete piece, or 0.
func (s *sentenceSplitter) boundary() int {
	clause := firstClause
	if s.later {
		clause = longClause
	}
	for i, r := range s.text {
		if r == '\n' && i+1 >= minSentence {
			return i + 1
		}
		if !strings.ContainsRune(".!?…,;:", r) {
			continue
		}
		// Closing quotes belong to the sentence. The space after it must have
		// arrived: "3.5" and "..." are not over yet.
		end := i + 1
		for end < len(s.text) && strings.ContainsRune(`"'”’)]`, s.text[end]) {
			end++
		}
		if end >= len(s.text) || !unicode.IsSpace(s.text[end]) {
			continue
		}
		if strings.ContainsRune(",;:", r) {
			if end >= clause {
				return end
			}
			continue
		}
		if end >= minSentence && !(r == '.' && abbreviation(s.text[:i])) {
			return end
		}
	}
	return 0
}

// abbreviation reports whether a dot after text belongs to a list number
// ("1.") or a short capitalized form ("TP.", "Dr.") and does not end a sentence.
func abbreviation(text []rune) bool {
	start := len(text)
	for start > 0 && !unicode.IsSpace(text[start-1]) {
		start--
	}
	word := text[start:]
	if len(word) == 0 || len(word) > 3 {
		return false
	}
	if len(word) <= 2 && unicode.IsDigit(word[0]) && (start == 0 || text[start-1] == '\n') {
		return true
	}
	switch string(word) {
	case "TP", "Tp", "Q", "P", "Mr", "Ms", "Mrs", "Dr", "St", "ThS", "TS", "GS", "BS":
		return true
	}
	return false
}

// unfinished is the text after the last complete piece.
func (s *sentenceSplitter) unfinished() string {
	return strings.TrimLeftFunc(string(s.text), unicode.IsSpace)
}

// speakable removes what a voice should not read out: emoji and markdown.
// It is empty when no word is left.
func speakable(text string) string {
	text = filter(text)
	if !strings.ContainsFunc(text, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return ""
	}
	return strings.Join(strings.Fields(text), " ")
}

// filter works on single characters, so the filtered start of a text is the
// start of the filtered text.
func filter(text string) string {
	return strings.TrimLeftFunc(strings.Map(func(r rune) rune {
		if isEmoji(r) || strings.ContainsRune("*_`#~", r) {
			return -1
		}
		return r
	}, text), unicode.IsSpace)
}
