package sqlite

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ncruces/go-sqlite3/ext/fts5"
)

type sqliteSearchTokenKind uint8

const (
	sqliteSearchWordToken sqliteSearchTokenKind = iota
	sqliteSearchEmailToken
	sqliteSearchCompoundToken
)

type sqliteSearchToken struct {
	text       string
	start, end int
	kind       sqliteSearchTokenKind
}

type sqliteSearchTokenizer struct{}

func (sqliteSearchTokenizer) Tokenize(_ fts5.TokenizeFlag, text, _ string, callback fts5.TokenCallback) error {
	for _, token := range tokenizeSQLiteSearchText(text) {
		if err := callback(0, token.text, token.start, token.end); err != nil {
			return err
		}
	}
	return nil
}

func tokenizeSQLiteSearchText(text string) []sqliteSearchToken {
	var tokens []sqliteSearchToken
	for offset := 0; offset < len(text); {
		if end := sqliteSearchEmailEnd(text, offset); end > offset {
			tokens = append(tokens, sqliteSearchToken{
				text: strings.ToLower(text[offset:end]), start: offset, end: end, kind: sqliteSearchEmailToken,
			})
			offset = end
			continue
		}
		r, size := utf8.DecodeRuneInString(text[offset:])
		if !sqliteSearchWordRune(r) {
			offset += size
			continue
		}

		start := offset
		hasHyphen := false
		for offset < len(text) {
			r, size = utf8.DecodeRuneInString(text[offset:])
			if sqliteSearchWordRune(r) {
				offset += size
				continue
			}
			if r == '-' && offset+size < len(text) {
				next, _ := utf8.DecodeRuneInString(text[offset+size:])
				if sqliteSearchWordRune(next) {
					hasHyphen = true
					offset += size
					continue
				}
			}
			break
		}
		word := text[start:offset]
		if !hasHyphen {
			tokens = append(tokens, sqliteSearchToken{
				text: strings.ToLower(word), start: start, end: offset, kind: sqliteSearchWordToken,
			})
			continue
		}

		tokens = append(tokens, sqliteSearchToken{
			text: strings.ToLower(word), start: start, end: offset, kind: sqliteSearchCompoundToken,
		})
		partStart := start
		for i := start; i <= offset; i++ {
			if i != offset && text[i] != '-' {
				continue
			}
			if i > partStart {
				tokens = append(tokens, sqliteSearchToken{
					text: strings.ToLower(text[partStart:i]), start: partStart, end: i, kind: sqliteSearchWordToken,
				})
			}
			partStart = i + 1
		}
	}
	return tokens
}

func sqliteSearchWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r)
}

func sqliteSearchEmailEnd(text string, start int) int {
	if start >= len(text) || !sqliteSearchASCIIAlnum(text[start]) {
		return 0
	}
	if start > 0 {
		previous, _ := utf8.DecodeLastRuneInString(text[:start])
		if sqliteSearchWordRune(previous) || sqliteSearchEmailPunctuation(previous) {
			return 0
		}
	}
	localEnd := start
	for localEnd < len(text) && (sqliteSearchASCIIAlnum(text[localEnd]) || strings.ContainsRune("._-", rune(text[localEnd]))) {
		localEnd++
	}
	if localEnd == start || localEnd >= len(text) || text[localEnd] != '@' {
		return 0
	}
	domainStart := localEnd + 1
	end := domainStart
	hasDot := false
	for end < len(text) && (sqliteSearchASCIIAlnum(text[end]) || text[end] == '.' || text[end] == '-') {
		if text[end] == '.' {
			hasDot = true
		}
		end++
	}
	for end > domainStart && text[end-1] == '.' {
		end--
	}
	if end == domainStart || !hasDot || text[end-1] == '-' || strings.Contains(text[domainStart:end], "..") {
		return 0
	}
	if end < len(text) {
		next, _ := utf8.DecodeRuneInString(text[end:])
		if sqliteSearchWordRune(next) || (sqliteSearchEmailPunctuation(next) && next != '.') {
			return 0
		}
	}
	return end
}

func sqliteSearchEmailPunctuation(r rune) bool {
	return r == '.' || r == '_' || r == '-' || r == '@'
}

func sqliteSearchASCIIAlnum(char byte) bool {
	return (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9')
}
