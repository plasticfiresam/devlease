package main

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// hookSpace includes Python's additional ASCII whitespace characters.
func hookSpace(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

func hookWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}

func hookWordAt(s string, i int) bool {
	r, _ := utf8.DecodeRuneInString(s[i:])
	return hookWordRune(r)
}

func hookTokens(s string, member func(rune) bool, visit func(string)) {
	start := -1
	for i, r := range s {
		if member(r) {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			visit(s[start:i])
			start = -1
		}
	}
	if start >= 0 {
		visit(s[start:])
	}
}

func hookNameByte(c byte, first bool) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_' || !first && c >= '0' && c <= '9'
}

// hookVariable recognizes only simple $NAME and ${NAME} references, returning
// the original offset when the input is not a complete supported reference.
func hookVariable(s string, i int) (string, int) {
	start := i
	if i >= len(s) || s[i] != '$' {
		return "", start
	}
	i++
	braced := i < len(s) && s[i] == '{'
	if braced {
		i++
	}
	name := i
	if i >= len(s) || !hookNameByte(s[i], true) {
		return "", start
	}
	for i++; i < len(s) && hookNameByte(s[i], false); i++ {
	}
	end := i
	if braced {
		if i >= len(s) || s[i] != '}' {
			return "", start
		}
		i++
	}
	return s[name:end], i
}

func hookVariables(s string, visit func(string)) {
	for i := 0; i < len(s); i++ {
		if s[i] == '$' {
			if name, end := hookVariable(s, i); end > i {
				visit(name)
				i = end - 1
			}
		}
	}
}

func hookAssignmentEnd(word string) int {
	if len(word) == 0 || !hookNameByte(word[0], true) {
		return -1
	}
	for i := 1; i < len(word); i++ {
		if word[i] == '=' {
			return i
		}
		if !hookNameByte(word[i], false) {
			return -1
		}
	}
	return -1
}

// hookCommands scans Python-compatible simple-command boundaries without shell
// evaluation. Quotes remain in the tokens so substitutions stay inspectable.
// Each word slice belongs to the visitor and is never reused by the lexer.
// Empty commands still carry separators needed to track subshell scope.
func hookCommands(command string, visit func([]string, byte) bool) {
	var words []string
	for i := 0; i < len(command); {
		if end := hookIgnoredEnd(command, i); end > i {
			i = end
			continue
		}
		if end := hookReviewTextEnd(command, i); end > i {
			if !hookReviewCommand(words) {
				words = append(words, command[i:end])
			}
			i = end
			continue
		}
		if end := hookSeparatorEnd(command, i); end > i {
			if !visit(words, command[i]) {
				return
			}
			words = nil
			i = end
			continue
		}
		end := hookTokenEnd(command, i)
		words = append(words, command[i:end])
		i = end
	}
	visit(words, 0)
}

// Only unescaped references in double quotes expand in the calling shell.
// Leave escaped references for the child, where assignments may differ.
func hookShellText(word string, parent map[string]string) string {
	if len(word) < 2 || word[len(word)-1] != word[0] {
		return word
	}
	if word[0] == '\'' {
		return word[1 : len(word)-1]
	}
	if word[0] != '"' {
		return word
	}
	word = word[1 : len(word)-1]
	if !strings.ContainsAny(word, `\$`) {
		return word
	}
	var text strings.Builder
	text.Grow(len(word))
	for i := 0; i < len(word); i++ {
		if name, end := hookVariable(word, i); end > i {
			// Preserve punctuation in display names. The child's quoting
			// determines word boundaries. Do not recursively expand variables
			// or command substitutions supplied by a variable.
			if value, known := parent[name]; known && !strings.ContainsAny(value, "$`") {
				text.WriteString(value)
			} else {
				text.WriteString(word[i:end])
			}
			i = end - 1
			continue
		}
		if word[i] == '\\' && i+1 < len(word) && strings.ContainsRune("$`\"\\\n", rune(word[i+1])) {
			i++
			if word[i] == '\n' {
				continue
			}
		}
		text.WriteByte(word[i])
	}
	return text.String()
}

// Inspect substitutions without treating literal single-quoted arguments as
// shell programs. Their contents are parsed only when passed to a shell's -c.
// Omit the substitution from the returned shell source: its output is
// unknown, and parsing its body again in the child's scope would be wrong.
func hookSubstitutions(text string, visit func(string)) string {
	var result strings.Builder
	start := 0
	consume := func(i, end int, body string) {
		visit(body)
		result.WriteString(text[start:i])
		result.WriteByte(' ')
		start = end
	}
	quoted := false
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\\':
			i++
		case '\'':
			if !quoted {
				if end := hookQuotedEnd(text, i); end > i {
					i = end - 1
				}
			}
		case '"':
			quoted = !quoted
		case '`':
			if end := hookQuotedEnd(text, i); end > i {
				consume(i, end, text[i+1:end-1])
				i = end - 1
			}
		case '$':
			if i+1 < len(text) && text[i+1] == '(' {
				if end := hookSubstitutionEnd(text, i+2); end > i+2 {
					consume(i, end, text[i+2:end-1])
					i = end - 1
				}
			}
		}
	}
	if start == 0 {
		return text
	}
	result.WriteString(text[start:])
	return result.String()
}

func hookSubstitutionEnd(text string, start int) int {
	depth := 1
	for i := start; i < len(text); i++ {
		switch text[i] {
		case '\\':
			i++
		case '\'', '"', '`':
			if end := hookQuotedEnd(text, i); end > i {
				i = end - 1
			}
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return start
}

func hookIgnoredEnd(s string, start int) int {
	switch s[start] {
	case ' ', '\t':
		return start + 1
	case '\\':
		if start+1 < len(s) && s[start+1] == '\n' {
			return start + 2
		}
	case '#':
		if n := strings.IndexByte(s[start:], '\n'); n >= 0 {
			return start + n
		}
		return len(s)
	}
	return start
}

func hookReviewCommand(words []string) bool {
	return len(words) >= 3 && (words[0] == "glab" && words[1] == "mr" && words[2] == "create" ||
		words[0] == "gh" && words[1] == "pr" && words[2] == "create")
}

func hookSeparatorEnd(s string, start int) int {
	c := s[start]
	if c == '&' && start+1 < len(s) && s[start+1] == '>' {
		return start
	}
	if !strings.ContainsRune(";&|()\n", rune(c)) {
		return start
	}
	end := start + 1
	if (c == '&' || c == '|') && end < len(s) && s[end] == c {
		end++
	}
	return end
}

func hookTokenEnd(s string, start int) int {
	c := s[start]
	if (c == '<' || c == '>') && start+1 < len(s) && s[start+1] == '&' {
		return start + 2
	}
	if c == '&' && start+1 < len(s) && s[start+1] == '>' {
		end := start + 2
		if end < len(s) && s[end] == '>' {
			end++
		}
		return end
	}
	if c == '<' || c == '>' {
		end := start + 1
		for end < len(s) && (s[end] == '<' || s[end] == '>') {
			end++
		}
		return end
	}
	return hookWordEnd(s, start)
}

func hookWordEnd(s string, start int) int {
	i := start
word:
	for i < len(s) {
		switch s[i] {
		case '\'', '"', '`':
			end := hookQuotedEnd(s, i)
			if end == i {
				break word
			}
			i = end
		case '\\':
			if i+1 == len(s) {
				break word
			}
			i += 2
		case ' ', '\t', '\n', ';', '&', '|', '(', ')', '<', '>':
			break word
		default:
			i++
		}
	}
	if i == start {
		return start + 1 // Retain unmatched quote/escape bytes, as Python does.
	}
	return i
}

func hookQuotedEnd(s string, start int) int {
	quote := s[start]
	for i := start + 1; i < len(s); i++ {
		if quote != '\'' && s[i] == '\\' {
			i++
		} else if s[i] == quote {
			return i + 1
		}
	}
	return start
}

// hookReviewTextEnd recognizes literal review metadata only. Executable
// substitutions and unquoted heredocs remain visible to the policy check.
func hookReviewTextEnd(s string, start int) int {
	if start > 0 {
		r, _ := utf8.DecodeLastRuneInString(s[:start])
		if !hookSpace(r) {
			return start
		}
	}
	end := hookReviewFlagEnd(s, start)
	if end == start || end == len(s) || s[end] != ' ' && s[end] != '\t' {
		return start
	}
	end = hookHorizontalEnd(s, end)
	if end == len(s) {
		return start
	}
	value := end
	end = hookReviewValueEnd(s, value)
	if end == value {
		return start
	}
	if end == len(s) || strings.ContainsRune(" \t\n;&|()<>", rune(s[end])) {
		return end
	}
	return start
}

func hookReviewFlagEnd(s string, start int) int {
	for _, flag := range []string{"--description", "--body", "--title"} {
		if strings.HasPrefix(s[start:], flag) {
			return start + len(flag)
		}
	}
	return start
}

func hookReviewValueEnd(s string, start int) int {
	if s[start] == '\'' {
		return hookQuotedEnd(s, start)
	}
	if s[start] != '"' {
		return start
	}
	if document := hookDocumentEnd(s, start); document > start {
		return document
	}
	for i := start + 1; i < len(s); {
		switch s[i] {
		case '"':
			return i + 1
		case '\\':
			i += 2
		case '$', '`':
			return start
		default:
			i++
		}
	}
	return start
}

func hookHorizontalEnd(s string, start int) int {
	for start < len(s) && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	return start
}

// hookDocumentEnd accepts only the literal $(cat <<'TAG' ... TAG) review-text
// form. A quoted delimiter is required because an unquoted body may execute.
func hookDocumentEnd(s string, start int) int {
	tag, i := hookDocumentStart(s, start)
	if tag == "" {
		return start
	}
	for i < len(s) {
		if strings.HasPrefix(s[i:], tag+"\n") {
			i = hookHorizontalEnd(s, i+len(tag)+1)
			if strings.HasPrefix(s[i:], `)"`) {
				return i + 2
			}
			return start
		}
		n := strings.IndexByte(s[i:], '\n')
		if n < 0 {
			return start
		}
		i += n + 1
	}
	return start
}

func hookDocumentStart(s string, start int) (string, int) {
	if !strings.HasPrefix(s[start:], `"$(cat`) {
		return "", start
	}
	i := start + len(`"$(cat`)
	if i == len(s) || s[i] != ' ' && s[i] != '\t' {
		return "", start
	}
	i = hookHorizontalEnd(s, i)
	if !strings.HasPrefix(s[i:], "<<") {
		return "", start
	}
	i = hookHorizontalEnd(s, i+2)
	if i == len(s) || s[i] != '\'' && s[i] != '"' {
		return "", start
	}
	quote := s[i]
	i++
	tagStart := i
	for i < len(s) && hookWordAt(s, i) {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	if i == tagStart || i == len(s) || s[i] != quote {
		return "", start
	}
	tag := s[tagStart:i]
	i = hookHorizontalEnd(s, i+1)
	if i == len(s) || s[i] != '\n' {
		return "", start
	}
	return tag, i + 1
}
