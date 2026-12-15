// Package skills provides immutable skill catalogs and per-run activation.
package skills

import (
	"errors"
	"io"
	"io/fs"
	"regexp"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const (
	MaxBody     = 32 << 10
	maxHeader   = 8 << 10
	maxResource = 5 << 20
	maxBundle   = 20 << 20
)

var (
	ErrManifest    = errors.New("技能定义无效")
	namePattern    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
	versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	versionKey     = regexp.MustCompile(`(?m)^[ \t]*schema_version[ \t]*:`)
)

type Activation struct{ Explicit, Automatic, Model bool }
type Requirements struct{ Tools, Skills []string }
type Resource struct{ ID, Path, Type string }
type Output struct {
	Type    string
	Formats []string
}
type Manifest struct {
	SchemaVersion                        int `yaml:"schema_version"`
	Name, Version, Description, Category string
	Triggers                             []string
	Activation                           Activation
	Requires                             Requirements
	Resources                            []Resource
	Output                               Output
}

func validScope(s string) bool {
	switch s {
	case "system", "tenant", "user", "workspace":
		return true
	}
	return false
}

func ValidID(id string) bool {
	scope, name, qualified := strings.Cut(id, ":")
	if !qualified {
		return namePattern.MatchString(id)
	}
	return validScope(scope) && namePattern.MatchString(name)
}

// Legacy headers used a loose line format (including unindented continuation
// text). Do not attempt a legacy fallback after a versioned decode fails.
func legacy(m *Manifest, header string) {
	for _, line := range strings.Split(header, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch strings.TrimSpace(k) {
		case "name":
			m.Name = v
		case "description":
			m.Description = v
		case "triggers":
			m.Triggers = strings.Split(v, ",")
		}
	}
}

func Parse(dir string, data []byte) (Manifest, string, error) {
	var m Manifest
	if !namePattern.MatchString(dir) || len(data) > MaxBody+maxHeader || !utf8.Valid(data) {
		return m, "", ErrManifest
	}
	m.Activation = Activation{true, true, true}
	body := strings.ReplaceAll(string(data), "\r\n", "\n")
	if head, rest, ok := strings.Cut(body, "\n"); ok && strings.TrimSpace(head) == "---" {
		var header strings.Builder
		for {
			line, tail, more := strings.Cut(rest, "\n")
			if !more || header.Len() > maxHeader {
				return m, "", ErrManifest
			}
			if strings.TrimSpace(line) == "---" {
				body = tail
				break
			}
			header.WriteString(line)
			header.WriteByte('\n')
			rest = tail
		}
		var fields map[string]any
		headerText := header.String()
		// Preserve loose historical headers, but reject malformed or unsupported
		// versioned documents, including those with a quoted version key.
		if versionKey.MatchString(headerText) || (yaml.Unmarshal([]byte(headerText), &fields) == nil && fields["schema_version"] != nil) {
			dec := yaml.NewDecoder(strings.NewReader(header.String()))
			dec.KnownFields(true)
			if dec.Decode(&m) != nil || dec.Decode(new(any)) != io.EOF || m.SchemaVersion != 1 || !versionPattern.MatchString(m.Version) || strings.TrimSpace(m.Description) == "" {
				return m, "", ErrManifest
			}
		} else {
			legacy(&m, header.String())
		}
	}
	if m.SchemaVersion == 0 && m.Name == "" {
		m.Name = dir
	}
	body = strings.TrimSpace(body)
	if m.Name != dir || body == "" || len(body) > MaxBody || len(m.Description) > 1024 || strings.ContainsAny(m.Description, "\r\n") {
		return m, "", ErrManifest
	}
	seen := map[string]bool{}
	triggers := m.Triggers[:0]
	for _, word := range m.Triggers {
		word = strings.TrimSpace(word)
		key := strings.ToLower(word)
		if len(word) > 128 || strings.ContainsAny(word, "\r\n") {
			return m, "", ErrManifest
		}
		if word != "" && !seen[key] {
			triggers = append(triggers, word)
			seen[key] = true
		}
	}
	m.Triggers = triggers
	for _, id := range m.Requires.Skills {
		if !strings.Contains(id, ":") || !ValidID(id) {
			return m, "", ErrManifest
		}
	}
	for _, tool := range m.Requires.Tools {
		if !namePattern.MatchString(tool) {
			return m, "", ErrManifest
		}
	}
	ids := map[string]bool{}
	if len(m.Resources) > 99 {
		return m, "", ErrManifest
	}
	for _, res := range m.Resources {
		if ids[res.ID] || !namePattern.MatchString(res.ID) || !fs.ValidPath(res.Path) || res.Path == "." || strings.ContainsAny(res.Path, `\:`) || res.Type == "" {
			return m, "", ErrManifest
		}
		ids[res.ID] = true
	}
	return m, body, nil
}
