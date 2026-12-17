package config

import (
	"fmt"
	"regexp"
	"strings"
)

var dotEnvRe = regexp.MustCompile(`^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*?)\s*$`)
var trailingComment = regexp.MustCompile(`\s+#.*$`)

// ParseDotEnv reads KEY=value lines: `export` prefix, double quotes (with \n, \" and \\), single quotes and trailing
// ` # comments` on unquoted or quoted values.
func ParseDotEnv(text string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSuffix(line, "\r")
		m := dotEnvRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		value := strings.TrimSpace(m[2])
		if parsed, ok := parseQuotedDotEnv(value); ok {
			out[m[1]] = parsed
			continue
		}
		out[m[1]] = trailingComment.ReplaceAllString(value, "")
	}
	return out
}

func parseQuotedDotEnv(v string) (string, bool) {
	if len(v) < 2 {
		return "", false
	}
	quote := v[0]
	if quote != '"' && quote != '\'' {
		return "", false
	}
	var b strings.Builder
	for i := 1; i < len(v); i++ {
		c := v[i]
		if quote == '"' && c == '\\' && i+1 < len(v) {
			i++
			switch v[i] {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case '"', '\\':
				b.WriteByte(v[i])
			default:
				b.WriteByte('\\')
				b.WriteByte(v[i])
			}
			continue
		}
		if c == quote {
			rest := strings.TrimSpace(v[i+1:])
			if rest == "" || strings.HasPrefix(rest, "#") {
				return b.String(), true
			}
			return "", false
		}
		b.WriteByte(c)
	}
	return "", false
}

var varRe = regexp.MustCompile(`\$\$|\$\{([A-Za-z_][A-Za-z0-9_]*)(?:(:?[-?+])([^}]*))?\}`)

// Interpolate expands ${VAR} in every string of a YAML value with compose's syntax (:-, -, :?, ?, :+, +).
// `$$` escapes a literal `$` (so `$${VAR}` produces `${VAR}`). It returns a new value.
func Interpolate(value any, vars map[string]string) any { return interpolateAt(value, vars, "", nil) }

// interpolateWarn is Interpolate that tells unset about every plain `${VAR}` (no default, no `?`, no `+`) whose VAR
// is set nowhere, so it becomes "" without a word: often a shell variable written with braces in a `cmd`.
func interpolateWarn(value any, vars map[string]string, unset func(name, path string)) any {
	return interpolateAt(value, vars, "", unset)
}

func interpolateAt(value any, vars map[string]string, path string, unset func(name, path string)) any {
	switch x := value.(type) {
	case string:
		return varRe.ReplaceAllStringFunc(x, func(s string) string {
			if s == "$$" {
				return "$"
			}
			m := varRe.FindStringSubmatch(s)
			v, set := vars[m[1]]
			if !set && m[2] == "" && unset != nil {
				unset(m[1], path)
			}
			// with a colon, an empty value counts as unset
			present := set && (v != "" || !strings.HasPrefix(m[2], ":"))
			switch strings.TrimPrefix(m[2], ":") {
			case "-":
				if !present {
					return m[3]
				}
			case "?":
				if !present {
					msg := "required variable " + m[1] + " is missing a value"
					if m[3] != "" {
						msg += ": " + m[3]
					}
					fail(msg, path)
				}
			case "+":
				if present {
					return m[3]
				}
				return ""
			}
			return v
		})
	case []any:
		out := make([]any, len(x))
		for i, v := range x {
			out[i] = interpolateAt(v, vars, fmt.Sprintf("%s[%d]", path, i), unset)
		}
		return out
	case *Map:
		out := NewMap()
		for _, k := range x.keys {
			at := k
			if path != "" {
				at = path + "." + k
			}
			out.Set(k, interpolateAt(x.vals[k], vars, at, unset))
		}
		return out
	}
	return value
}
