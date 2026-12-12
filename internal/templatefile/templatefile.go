// Package templatefile reads and writes task templates as Markdown files with
// YAML front matter: the template's fields in the front matter, the prompt as
// the body. It covers the small YAML subset these files need (one
// "key: value" per line, values bare, "double-quoted" or 'single-quoted') so
// the runner stays free of a YAML dependency. Files are written with
// double-quoted values, which are valid YAML.
package templatefile

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

const delimiter = "---"

// Template is the plaintext of a template. An empty string stands for an
// unset field; ID is empty for a template that does not exist on the server
// yet.
type Template struct {
	ID              string
	Name            string
	Title           string
	Agent           string
	Model           string
	Mode            string
	DefaultRunnerID string
	Prompt          string
}

// fields lists the front matter keys in file order.
var fields = []struct {
	key string
	ptr func(*Template) *string
}{
	{"id", func(t *Template) *string { return &t.ID }},
	{"name", func(t *Template) *string { return &t.Name }},
	{"title", func(t *Template) *string { return &t.Title }},
	{"agent", func(t *Template) *string { return &t.Agent }},
	{"model", func(t *Template) *string { return &t.Model }},
	{"mode", func(t *Template) *string { return &t.Mode }},
	{"default_runner_id", func(t *Template) *string { return &t.DefaultRunnerID }},
}

// Marshal renders t as a file. Unset fields are left out of the front
// matter. The body is the prompt followed by one newline, which Parse drops
// again, so a prompt survives the round trip byte for byte.
func Marshal(t Template) []byte {
	var b bytes.Buffer
	b.WriteString(delimiter + "\n")
	for _, f := range fields {
		if v := *f.ptr(&t); v != "" {
			fmt.Fprintf(&b, "%s: %s\n", f.key, strconv.Quote(v))
		}
	}
	b.WriteString(delimiter + "\n")
	b.WriteString(t.Prompt)
	b.WriteString("\n")
	return b.Bytes()
}

// Parse reads a file written by Marshal or edited by hand.
func Parse(data []byte) (Template, error) {
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !strings.HasPrefix(text, delimiter+"\n") {
		return Template{}, fmt.Errorf("missing front matter: the file must start with a %q line", delimiter)
	}
	rest := text[len(delimiter)+1:]

	end := strings.Index(rest, "\n"+delimiter+"\n")
	var header, body string
	switch {
	case strings.HasPrefix(rest, delimiter+"\n"):
		header, body = "", rest[len(delimiter)+1:]
	case end >= 0:
		header, body = rest[:end], rest[end+len(delimiter)+2:]
	case strings.HasSuffix(rest, "\n"+delimiter):
		header, body = strings.TrimSuffix(rest, "\n"+delimiter), ""
	default:
		return Template{}, fmt.Errorf("unterminated front matter: no closing %q line", delimiter)
	}

	var t Template
	seen := map[string]bool{}
	for i, line := range strings.Split(header, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		key, raw, ok := strings.Cut(trimmed, ":")
		if !ok {
			return Template{}, fmt.Errorf("front matter line %d: want \"key: value\", got %q", i+2, line)
		}
		key = strings.TrimSpace(key)
		ptr := fieldPtr(&t, key)
		if ptr == nil {
			return Template{}, fmt.Errorf("front matter line %d: unknown key %q", i+2, key)
		}
		if seen[key] {
			return Template{}, fmt.Errorf("front matter line %d: duplicate key %q", i+2, key)
		}
		seen[key] = true

		value, err := parseValue(strings.TrimSpace(raw))
		if err != nil {
			return Template{}, fmt.Errorf("front matter line %d (%s): %w", i+2, key, err)
		}
		*ptr = value
	}

	t.Prompt = strings.TrimSuffix(body, "\n")
	return t, nil
}

// Slug turns a template name into a file name stem: lowercase letters and
// digits, everything else collapsed into single dashes.
func Slug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash && b.Len() > 0 {
			b.WriteRune('-')
			dash = true
		}
	}
	slug := strings.TrimSuffix(b.String(), "-")
	if slug == "" {
		return "template"
	}
	return slug
}

func fieldPtr(t *Template, key string) *string {
	for _, f := range fields {
		if f.key == key {
			return f.ptr(t)
		}
	}
	return nil
}

// parseValue reads a scalar: "double-quoted" (Go/YAML escapes),
// 'single-quoted' (” for a quote), or bare; an empty, ~ or null value means
// unset.
func parseValue(raw string) (string, error) {
	switch {
	case strings.HasPrefix(raw, `"`):
		v, err := strconv.Unquote(raw)
		if err != nil {
			return "", fmt.Errorf("bad double-quoted value %s", raw)
		}
		return v, nil
	case strings.HasPrefix(raw, "'"):
		if len(raw) < 2 || !strings.HasSuffix(raw, "'") {
			return "", fmt.Errorf("unterminated single-quoted value %s", raw)
		}
		return strings.ReplaceAll(raw[1:len(raw)-1], "''", "'"), nil
	case raw == "~" || raw == "null":
		return "", nil
	default:
		return raw, nil
	}
}
