package sync

import (
	"encoding/json"
	"strings"
)

// Frontmatter holds the core Agent Skills metadata extracted from SKILL.md.
type Frontmatter struct {
	Name        string
	Description string
}

// ParseFrontmatter extracts YAML frontmatter (--- ... ---) from a SKILL.md file
// without third-party dependencies. Supports quoted strings and block scalars (> / |).
func ParseFrontmatter(content string) Frontmatter {
	var fm Frontmatter

	content = strings.TrimPrefix(content, "\xef\xbb\xbf")
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if len(lines) < 3 || strings.TrimSpace(lines[0]) != "---" {
		return fm
	}

	endIdx := findFrontmatterEnd(lines)
	if endIdx == -1 {
		return fm
	}

	fmLines := lines[1:endIdx]
	for i := 0; i < len(fmLines); i++ {
		line := fmLines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			continue
		}

		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}

		key := strings.ToLower(strings.TrimSpace(line[:colon]))
		val := strings.TrimSpace(line[colon+1:])

		if isBlockScalarHeader(val) {
			val, i = consumeBlockScalar(fmLines, i)
		} else {
			val = unquoteYAML(val)
		}

		switch key {
		case "name":
			fm.Name = val
		case "description":
			fm.Description = val
		}
	}

	return fm
}

func findFrontmatterEnd(lines []string) int {
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			return i
		}
	}

	return -1
}

// isBlockScalarHeader reports whether val starts a block scalar, such as "|", ">-" or "|2+".
func isBlockScalarHeader(val string) bool {
	return val != "" && (val[0] == '|' || val[0] == '>') && strings.Trim(val[1:], "+-123456789") == ""
}

func consumeBlockScalar(lines []string, idx int) (string, int) {
	var block []string

	for idx+1 < len(lines) {
		next := lines[idx+1]
		if strings.HasPrefix(next, " ") || strings.HasPrefix(next, "\t") || strings.TrimSpace(next) == "" {
			block = append(block, strings.TrimSpace(next))
			idx++
		} else {
			break
		}
	}

	return strings.TrimSpace(strings.Join(block, " ")), idx
}

func unquoteYAML(s string) string {
	s = strings.TrimSpace(s)
	if len(s) < 2 || s[0] != s[len(s)-1] {
		return s
	}

	inner := s[1 : len(s)-1]

	switch s[0] {
	case '\'':
		return strings.ReplaceAll(inner, "''", "'")
	case '"':
		// JSON strings are a subset of YAML double-quoted scalars. Text with a
		// YAML-only escape stays as written.
		var decoded string
		if err := json.Unmarshal([]byte(s), &decoded); err == nil {
			return decoded
		}

		return inner
	default:
		return s
	}
}
