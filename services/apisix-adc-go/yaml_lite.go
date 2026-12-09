package main

// yaml_lite.go — a deliberately tiny YAML-subset reader for apisix-adc config
// files. It exists so the GitOps pipeline needs no third-party YAML
// dependency pinned in CI. Supported subset:
//
//   - block mappings by indentation (spaces only)
//   - block sequences ("- item")
//   - scalars: strings (bare or quoted), ints, floats, bools
//   - flow collections: [a, b] and {k: v} on one line
//   - comments (#) and blank lines
//   - map keys containing ':' when quoted ("core-svc:8080": 1)
//
// Anything outside the subset is a parse error (fail-closed) — never a guess.

import (
	"fmt"
	"strconv"
	"strings"
)

type yline struct {
	indent int
	text   string
	n      int // 1-based source line for errors
}

func lexYAML(src string) ([]yline, error) {
	var out []yline
	for i, raw := range strings.Split(src, "\n") {
		if strings.Contains(raw, "\t") {
			return nil, fmt.Errorf("line %d: tabs not allowed for indentation", i+1)
		}
		trimmed := strings.TrimRight(raw, " \r")
		content := stripComment(trimmed)
		if strings.TrimSpace(content) == "" {
			continue
		}
		indent := len(content) - len(strings.TrimLeft(content, " "))
		out = append(out, yline{indent: indent, text: strings.TrimSpace(content), n: i + 1})
	}
	return out, nil
}

func stripComment(s string) string {
	inQ := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQ != 0 {
			if c == inQ {
				inQ = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			inQ = c
		}
		if c == '#' && (i == 0 || s[i-1] == ' ') {
			return strings.TrimRight(s[:i], " ")
		}
	}
	return s
}

func parseYAMLLite(src string) (*Config, error) {
	lines, err := lexYAML(src)
	if err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("empty config")
	}
	v, _, err := parseBlock(lines, 0, lines[0].indent)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("top-level must be a mapping")
	}
	return configFromMap(m)
}

// parseBlock parses a block (map or list) starting at index i with the given
// indent; returns the value and the index of the first unconsumed line.
func parseBlock(lines []yline, i int, indent int) (interface{}, int, error) {
	if i >= len(lines) {
		return nil, i, fmt.Errorf("unexpected end of input")
	}
	if strings.HasPrefix(lines[i].text, "- ") || lines[i].text == "-" {
		return parseList(lines, i, indent)
	}
	return parseMap(lines, i, indent)
}

func parseMap(lines []yline, i int, indent int) (map[string]interface{}, int, error) {
	out := map[string]interface{}{}
	for i < len(lines) {
		ln := lines[i]
		if ln.indent < indent {
			break
		}
		if ln.indent > indent {
			return nil, i, fmt.Errorf("line %d: unexpected indentation", ln.n)
		}
		key, rest, err := splitKey(ln.text, ln.n)
		if err != nil {
			return nil, i, err
		}
		if rest == "" {
			// nested block or null
			if i+1 < len(lines) && lines[i+1].indent > indent {
				v, ni, err := parseBlock(lines, i+1, lines[i+1].indent)
				if err != nil {
					return nil, i, err
				}
				out[key] = v
				i = ni
			} else {
				out[key] = nil
				i++
			}
		} else {
			v, err := parseScalar(rest, ln.n)
			if err != nil {
				return nil, i, err
			}
			out[key] = v
			i++
		}
	}
	return out, i, nil
}

func parseList(lines []yline, i int, indent int) ([]interface{}, int, error) {
	var out []interface{}
	for i < len(lines) {
		ln := lines[i]
		if ln.indent < indent || !(strings.HasPrefix(ln.text, "- ") || ln.text == "-") {
			break
		}
		if ln.indent != indent {
			return nil, i, fmt.Errorf("line %d: bad list indentation", ln.n)
		}
		rest := strings.TrimSpace(strings.TrimPrefix(ln.text, "-"))
		if rest == "" {
			// nested block under the dash
			if i+1 < len(lines) && lines[i+1].indent > indent {
				v, ni, err := parseBlock(lines, i+1, lines[i+1].indent)
				if err != nil {
					return nil, i, err
				}
				out = append(out, v)
				i = ni
			} else {
				out = append(out, nil)
				i++
			}
			continue
		}
		// inline first key of a map item: "- id: foo" possibly followed by
		// sibling keys indented to align after "- "
		key, val, kerr := splitKey(rest, ln.n)
		if kerr != nil {
			// plain scalar list item
			v, err := parseScalar(rest, ln.n)
			if err != nil {
				return nil, i, err
			}
			out = append(out, v)
			i++
			continue
		}
		item := map[string]interface{}{}
		childIndent := indent + 2
		if val == "" {
			if i+1 < len(lines) && lines[i+1].indent > childIndent {
				v, ni, err := parseBlock(lines, i+1, lines[i+1].indent)
				if err != nil {
					return nil, i, err
				}
				item[key] = v
				i = ni
			} else {
				item[key] = nil
				i++
			}
		} else {
			v, err := parseScalar(val, ln.n)
			if err != nil {
				return nil, i, err
			}
			item[key] = v
			i++
		}
		// sibling keys of this item
		for i < len(lines) && lines[i].indent == childIndent && !strings.HasPrefix(lines[i].text, "-") {
			sl := lines[i]
			k2, rest2, err := splitKey(sl.text, sl.n)
			if err != nil {
				return nil, i, err
			}
			if rest2 == "" {
				if i+1 < len(lines) && lines[i+1].indent > childIndent {
					v, ni, err := parseBlock(lines, i+1, lines[i+1].indent)
					if err != nil {
						return nil, i, err
					}
					item[k2] = v
					i = ni
				} else {
					item[k2] = nil
					i++
				}
			} else {
				v, err := parseScalar(rest2, sl.n)
				if err != nil {
					return nil, i, err
				}
				item[k2] = v
				i++
			}
		}
		out = append(out, item)
	}
	return out, i, nil
}

// splitKey splits "key: value" or "key:"; quoted keys may contain ':'.
func splitKey(s string, n int) (string, string, error) {
	if len(s) > 0 && (s[0] == '"' || s[0] == '\'') {
		q := s[0]
		end := strings.IndexByte(s[1:], q)
		if end < 0 {
			return "", "", fmt.Errorf("line %d: unterminated quoted key", n)
		}
		key := s[1 : 1+end]
		after := strings.TrimSpace(s[2+end:])
		if !strings.HasPrefix(after, ":") {
			return "", "", fmt.Errorf("line %d: expected ':' after quoted key", n)
		}
		return key, strings.TrimSpace(after[1:]), nil
	}
	idx := strings.Index(s, ": ")
	if idx < 0 {
		if strings.HasSuffix(s, ":") {
			return strings.TrimSpace(s[:len(s)-1]), "", nil
		}
		return "", "", fmt.Errorf("line %d: expected 'key: value'", n)
	}
	return strings.TrimSpace(s[:idx]), strings.TrimSpace(s[idx+2:]), nil
}

func parseScalar(s string, n int) (interface{}, error) {
	if s == "" {
		return nil, nil
	}
	if s[0] == '"' && len(s) >= 2 && s[len(s)-1] == '"' {
		var v string
		if err := jsonUnmarshalString(s, &v); err != nil {
			return nil, fmt.Errorf("line %d: bad quoted string", n)
		}
		return v, nil
	}
	if s[0] == '\'' && len(s) >= 2 && s[len(s)-1] == '\'' {
		return s[1 : len(s)-1], nil
	}
	if s[0] == '[' {
		return parseFlow(s, n)
	}
	if s[0] == '{' {
		return parseFlowMap(s, n)
	}
	switch s {
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "null", "~":
		return nil, nil
	}
	if iv, err := strconv.Atoi(s); err == nil {
		return iv, nil
	}
	if fv, err := strconv.ParseFloat(s, 64); err == nil {
		return fv, nil
	}
	if strings.Contains(s, ": ") && !strings.HasPrefix(s, "env:") {
		return nil, fmt.Errorf("line %d: unquoted scalar containing ': ' (quote it)", n)
	}
	return s, nil
}

func parseFlow(s string, n int) ([]interface{}, error) {
	if len(s) < 2 || s[len(s)-1] != ']' {
		return nil, fmt.Errorf("line %d: unterminated flow list", n)
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	if inner == "" {
		return []interface{}{}, nil
	}
	var out []interface{}
	for _, part := range splitFlow(inner) {
		v, err := parseScalar(strings.TrimSpace(part), n)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func parseFlowMap(s string, n int) (map[string]interface{}, error) {
	if len(s) < 2 || s[len(s)-1] != '}' {
		return nil, fmt.Errorf("line %d: unterminated flow map", n)
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	out := map[string]interface{}{}
	if inner == "" {
		return out, nil
	}
	for _, part := range splitFlow(inner) {
		k, v, err := splitKey(strings.TrimSpace(part), n)
		if err != nil {
			return nil, err
		}
		vv, err := parseScalar(v, n)
		if err != nil {
			return nil, err
		}
		out[k] = vv
	}
	return out, nil
}

// splitFlow splits on commas not inside quotes/brackets.
func splitFlow(s string) []string {
	var parts []string
	depth := 0
	inQ := byte(0)
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQ != 0 {
			if c == inQ {
				inQ = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			inQ = c
		case '[', '{':
			depth++
		case ']', '}':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

// configFromMap converts the generic parsed mapping into a Config struct.
func configFromMap(m map[string]interface{}) (*Config, error) {
	c := &Config{}
	if v, ok := m["version"]; ok {
		if s, ok := v.(string); ok {
			c.Version = s
		} else {
			c.Version = fmt.Sprint(v)
		}
	}
	if v, ok := m["services"]; ok {
		list, ok := v.([]interface{})
		if !ok {
			return nil, fmt.Errorf("services must be a list")
		}
		for _, item := range list {
			s, err := serviceFromMap(item)
			if err != nil {
				return nil, err
			}
			c.Services = append(c.Services, *s)
		}
	}
	if v, ok := m["routes"]; ok {
		list, ok := v.([]interface{})
		if !ok {
			return nil, fmt.Errorf("routes must be a list")
		}
		for _, item := range list {
			r, err := routeFromMap(item)
			if err != nil {
				return nil, err
			}
			c.Routes = append(c.Routes, *r)
		}
	}
	return c, nil
}

func asMap(v interface{}) (map[string]interface{}, error) {
	m, ok := v.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("expected mapping, got %T", v)
	}
	return m, nil
}

func getStr(m map[string]interface{}, k string) string {
	if v, ok := m[k]; ok && v != nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func getStrList(m map[string]interface{}, k string) []string {
	v, ok := m[k]
	if !ok {
		return nil
	}
	list, ok := v.([]interface{})
	if !ok {
		return nil
	}
	var out []string
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func getLabels(m map[string]interface{}) map[string]string {
	v, ok := m["labels"]
	if !ok {
		return nil
	}
	lm, ok := v.(map[string]interface{})
	if !ok {
		return nil
	}
	out := map[string]string{}
	for k, vv := range lm {
		if s, ok := vv.(string); ok {
			out[k] = s
		} else {
			out[k] = fmt.Sprint(vv)
		}
	}
	return out
}

func getPlugins(m map[string]interface{}) map[string]interface{} {
	v, ok := m["plugins"]
	if !ok {
		return nil
	}
	pm, ok := v.(map[string]interface{})
	if !ok {
		return nil
	}
	return pm
}

func upstreamFromMap(v interface{}) (*Upstream, error) {
	if v == nil {
		return nil, nil
	}
	m, err := asMap(v)
	if err != nil {
		return nil, fmt.Errorf("upstream: %w", err)
	}
	u := &Upstream{Type: getStr(m, "type"), Scheme: getStr(m, "scheme")}
	if nv, ok := m["nodes"]; ok {
		nm, err := asMap(nv)
		if err != nil {
			return nil, fmt.Errorf("upstream nodes: %w", err)
		}
		u.Nodes = map[string]int{}
		for k, vv := range nm {
			switch w := vv.(type) {
			case int:
				u.Nodes[k] = w
			case float64:
				u.Nodes[k] = int(w)
			default:
				return nil, fmt.Errorf("upstream node %q weight must be a number", k)
			}
		}
	}
	if rv, ok := m["retries"]; ok && rv != nil {
		if ri, ok := rv.(int); ok {
			u.Retries = &ri
		}
	}
	if tv, ok := m["timeout"]; ok && tv != nil {
		tm, err := asMap(tv)
		if err != nil {
			return nil, fmt.Errorf("upstream timeout: %w", err)
		}
		u.Timeout = &Timeout{
			Connect: toFloat(tm["connect"]),
			Send:    toFloat(tm["send"]),
			Read:    toFloat(tm["read"]),
		}
	}
	return u, nil
}

func toFloat(v interface{}) float64 {
	switch t := v.(type) {
	case int:
		return float64(t)
	case float64:
		return t
	}
	return 0
}

func serviceFromMap(v interface{}) (*Service, error) {
	m, err := asMap(v)
	if err != nil {
		return nil, fmt.Errorf("service: %w", err)
	}
	u, err := upstreamFromMap(m["upstream"])
	if err != nil {
		return nil, err
	}
	s := &Service{ID: getStr(m, "id"), Desc: getStr(m, "desc"),
		Plugins: getPlugins(m), Labels: getLabels(m)}
	if u != nil {
		s.Upstream = *u
	}
	return s, nil
}

func routeFromMap(v interface{}) (*Route, error) {
	m, err := asMap(v)
	if err != nil {
		return nil, fmt.Errorf("route: %w", err)
	}
	r := &Route{
		ID: getStr(m, "id"), URI: getStr(m, "uri"), Desc: getStr(m, "desc"),
		Service: getStr(m, "service_id"),
		Methods: getStrList(m, "methods"), Hosts: getStrList(m, "hosts"),
		Plugins: getPlugins(m), Labels: getLabels(m),
	}
	u, err := upstreamFromMap(m["upstream"])
	if err != nil {
		return nil, err
	}
	r.Upstream = u
	if ev, ok := m["enable_websocket"]; ok && ev != nil {
		if b, ok := ev.(bool); ok {
			r.Enable = &b
		}
	}
	return r, nil
}

func jsonUnmarshalString(s string, out *string) error {
	// minimal JSON string unquote for double-quoted scalars
	var v interface{}
	if err := jsonUnmarshal([]byte(s), &v); err != nil {
		return err
	}
	sv, ok := v.(string)
	if !ok {
		return fmt.Errorf("not a string")
	}
	*out = sv
	return nil
}
