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
		if end := sqliteSearchNumberEnd(text, offset); end > offset {
			tokens = append(tokens, sqliteSearchToken{
				text: strings.ToLower(text[offset:end]), start: offset, end: end, kind: sqliteSearchWordToken,
			})
			offset = end
			continue
		}
		if urlTokens, end := sqliteSearchURLTokens(text, offset); end > offset {
			tokens = append(tokens, urlTokens...)
			offset = end
			continue
		}
		if end := sqliteSearchSlashCompoundEnd(text, offset); end > offset {
			tokens = append(tokens, sqliteSearchToken{
				text: strings.ToLower(text[offset:end]), start: offset, end: end, kind: sqliteSearchCompoundToken,
			})
			offset = end
			continue
		}
		if end := sqliteSearchURLPathEnd(text, offset); end > offset {
			tokens = append(tokens, sqliteSearchToken{
				text: strings.ToLower(text[offset:end]), start: offset, end: end, kind: sqliteSearchWordToken,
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

func sqliteSearchNumberEnd(text string, start int) int {
	if start >= len(text) {
		return 0
	}
	offset := start
	signed := text[offset] == '-' || text[offset] == '+'
	if signed {
		if offset+1 >= len(text) || !sqliteSearchASCIIDigit(text[offset+1]) {
			return 0
		}
		if start > 0 {
			previous, _ := utf8.DecodeLastRuneInString(text[:start])
			if sqliteSearchWordRune(previous) {
				return 0
			}
		}
		offset++
	} else if !sqliteSearchASCIIDigit(text[offset]) {
		return 0
	}

	for offset < len(text) && sqliteSearchASCIIDigit(text[offset]) {
		offset++
	}
	dotCount := 0
	for offset+1 < len(text) && text[offset] == '.' && sqliteSearchASCIIDigit(text[offset+1]) {
		dotCount++
		offset++
		for offset < len(text) && sqliteSearchASCIIDigit(text[offset]) {
			offset++
		}
	}
	exponent := false
	if offset < len(text) && (text[offset] == 'e' || text[offset] == 'E') {
		exponentOffset := offset + 1
		if exponentOffset < len(text) && (text[exponentOffset] == '-' || text[exponentOffset] == '+') {
			exponentOffset++
		}
		digitStart := exponentOffset
		for exponentOffset < len(text) && sqliteSearchASCIIDigit(text[exponentOffset]) {
			exponentOffset++
		}
		if exponentOffset > digitStart {
			offset = exponentOffset
			exponent = true
		}
	}
	if !signed && dotCount == 0 && !exponent {
		return 0
	}
	if offset < len(text) {
		next, _ := utf8.DecodeRuneInString(text[offset:])
		if sqliteSearchWordRune(next) {
			return 0
		}
	}
	return offset
}

func sqliteSearchURLTokens(text string, start int) ([]sqliteSearchToken, int) {
	protocolEnd := sqliteSearchProtocolEnd(text, start)
	hostStart := start
	var tokens []sqliteSearchToken
	if protocolEnd > start {
		tokens = append(tokens, sqliteSearchToken{
			text: strings.ToLower(text[start:protocolEnd]), start: start, end: protocolEnd, kind: sqliteSearchWordToken,
		})
		hostStart = protocolEnd
	} else if start > 0 {
		previous, _ := utf8.DecodeLastRuneInString(text[:start])
		if sqliteSearchWordRune(previous) {
			return nil, 0
		}
	}
	hostEnd := sqliteSearchHostEnd(text, hostStart)
	if hostEnd == hostStart || !strings.Contains(text[hostStart:hostEnd], ".") {
		if protocolEnd > start {
			return tokens, protocolEnd
		}
		return nil, 0
	}
	urlEnd := sqliteSearchURLTailEnd(text, hostStart, hostEnd)
	if urlEnd < hostEnd {
		return nil, 0
	}
	if urlEnd > hostEnd {
		tokens = append(tokens, sqliteSearchToken{
			text: strings.ToLower(text[hostStart:urlEnd]), start: hostStart, end: urlEnd, kind: sqliteSearchWordToken,
		})
	}
	tokens = append(tokens, sqliteSearchToken{
		text: strings.ToLower(text[hostStart:hostEnd]), start: hostStart, end: hostEnd, kind: sqliteSearchWordToken,
	})
	if pathStart := hostEnd; pathStart < urlEnd && text[pathStart] == '/' {
		pathEnd := pathStart
		for pathEnd < urlEnd && text[pathEnd] != '?' && text[pathEnd] != '#' {
			pathEnd++
		}
		if pathEnd > pathStart+1 {
			tokens = append(tokens, sqliteSearchToken{
				text: strings.ToLower(text[pathStart:pathEnd]), start: pathStart, end: pathEnd, kind: sqliteSearchWordToken,
			})
		}
	}
	return tokens, urlEnd
}

func sqliteSearchProtocolEnd(text string, start int) int {
	if start >= len(text) || !sqliteSearchASCIILetter(text[start]) {
		return 0
	}
	offset := start + 1
	for offset < len(text) {
		char := text[offset]
		if sqliteSearchASCIIAlnum(char) || strings.ContainsRune("+.-", rune(char)) {
			offset++
			continue
		}
		break
	}
	if offset+3 <= len(text) && text[offset:offset+3] == "://" {
		return offset + 3
	}
	return 0
}

func sqliteSearchHostEnd(text string, start int) int {
	end := start
	for end < len(text) && (sqliteSearchASCIIAlnum(text[end]) || text[end] == '.' || text[end] == '-') {
		end++
	}
	for end > start && text[end-1] == '.' {
		end--
	}
	return end
}

func sqliteSearchURLTailEnd(text string, start, hostEnd int) int {
	end := start
	for end < len(text) {
		r, size := utf8.DecodeRuneInString(text[end:])
		if unicode.IsSpace(r) || strings.ContainsRune("<>\"'`", r) {
			break
		}
		if end == hostEnd && !strings.ContainsRune(":/?#", r) {
			break
		}
		end += size
	}
	for end > hostEnd {
		r, size := utf8.DecodeLastRuneInString(text[start:end])
		if !strings.ContainsRune(".,;:!?)]}", r) {
			break
		}
		end -= size
	}
	return end
}

func sqliteSearchURLPathEnd(text string, start int) int {
	if start >= len(text) || text[start] != '/' {
		return 0
	}
	if start > 0 {
		previous, _ := utf8.DecodeLastRuneInString(text[:start])
		if sqliteSearchWordRune(previous) {
			return 0
		}
	}
	end := start
	for end < len(text) {
		r, size := utf8.DecodeRuneInString(text[end:])
		if unicode.IsSpace(r) || strings.ContainsRune("<>\"'`", r) {
			break
		}
		end += size
	}
	for end > start+1 {
		r, size := utf8.DecodeLastRuneInString(text[start:end])
		if !strings.ContainsRune(".,;:!?)]}", r) {
			break
		}
		end -= size
	}
	if end <= start+1 {
		return 0
	}
	return end
}

func sqliteSearchSlashCompoundEnd(text string, start int) int {
	if start >= len(text) {
		return 0
	}
	r, _ := utf8.DecodeRuneInString(text[start:])
	if !sqliteSearchWordRune(r) {
		return 0
	}
	offset := start
	hasSlash := false
	for offset < len(text) {
		r, size := utf8.DecodeRuneInString(text[offset:])
		if sqliteSearchWordRune(r) {
			offset += size
			continue
		}
		if r == '/' && offset+size < len(text) {
			next, _ := utf8.DecodeRuneInString(text[offset+size:])
			if sqliteSearchWordRune(next) {
				hasSlash = true
				offset += size
				continue
			}
		}
		break
	}
	if !hasSlash {
		return 0
	}
	return offset
}

func sqliteSearchASCIIDigit(char byte) bool {
	return char >= '0' && char <= '9'
}

func sqliteSearchASCIILetter(char byte) bool {
	return (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z')
}
