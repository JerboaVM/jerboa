package imageconfig

import (
	"bytes"
	"fmt"
	"strings"
)

// Values are the variables of a run, resolved: every variable of the Spec
// has one.
type Values map[string]string

// Resolve takes the environment of a run (KEY=VALUE, a later KEY winning)
// and returns the value of every variable of s, and the environment the
// program is to get: env without the secret variables. A required variable
// with no value, or a value a variable cannot take, is an error that names
// the variable and never the value.
func (s *Spec) Resolve(env []string) (Values, []string, error) {
	given := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		given[k] = v
	}
	values := Values{}
	var missing []string
	for _, name := range s.Names() {
		v := s.Vars[name]
		value, ok := given[name]
		switch {
		case ok:
		case v.Required:
			missing = append(missing, name)
			continue
		case v.Default != nil:
			value = *v.Default
		}
		if err := checkValue(name, value, v.Multiline); err != nil {
			return nil, nil, fmt.Errorf("templates: variable %w", err)
		}
		values[name] = value
	}
	if len(missing) > 0 {
		return nil, nil, fmt.Errorf("the image requires %s: set %s with -e or --env-file", strings.Join(missing, ", "), plural(len(missing), "it", "them"))
	}
	keep := make([]string, 0, len(env))
	for _, kv := range env {
		k, val, _ := strings.Cut(kv, "=")
		if v, ok := s.Vars[k]; ok && (v.Secret || strings.ContainsAny(val, "\r\n")) {
			// A value on several lines (a multiline variable) reaches the
			// rendered files only: the program's environment cannot carry
			// a line break, one variable per line.
			continue
		}
		keep = append(keep, kv)
	}
	return values, keep, nil
}

// Defaults are the values of a run that gives none. ok is false when a
// variable is required.
func (s *Spec) Defaults() (Values, bool) {
	if s.HasRequired() {
		return nil, false
	}
	values, _, err := s.Resolve(nil)
	if err != nil {
		return nil, false
	}
	return values, true
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// Render returns src with every ${NAME} of a variable in values replaced by
// its value, and every $${NAME} of one by the text ${NAME}. Anything else,
// ${OTHER} included, is left as it is: a template is the configuration file
// of a program that has a syntax of its own, which may use $ and ${...}
// too.
func Render(src []byte, values Values) ([]byte, error) {
	if len(src) > MaxTemplateSize {
		return nil, fmt.Errorf("template is larger than %d bytes", MaxTemplateSize)
	}
	var out bytes.Buffer
	out.Grow(len(src))
	for {
		i := bytes.Index(src, []byte("${"))
		if i < 0 {
			out.Write(src)
			break
		}
		escaped := i > 0 && src[i-1] == '$'
		end := bytes.IndexByte(src[i+2:], '}')
		if end < 0 {
			out.Write(src)
			break
		}
		name := string(src[i+2 : i+2+end])
		value, ok := values[name]
		if !ok {
			// Not ours: copy up to and including "${" and go on after it.
			out.Write(src[:i+2])
			src = src[i+2:]
			continue
		}
		if escaped {
			out.Write(src[:i-1])
			out.WriteString("${" + name + "}")
		} else {
			out.Write(src[:i])
			out.WriteString(value)
		}
		if out.Len() > MaxTemplateSize {
			return nil, fmt.Errorf("rendered template is larger than %d bytes", MaxTemplateSize)
		}
		src = src[i+2+end+1:]
	}
	if out.Len() > MaxTemplateSize {
		return nil, fmt.Errorf("rendered template is larger than %d bytes", MaxTemplateSize)
	}
	return out.Bytes(), nil
}

// Refs returns the names of the variables src uses as ${NAME}, in order of
// first use, for a build to check against what it declares.
func Refs(src []byte) []string {
	var names []string
	seen := map[string]bool{}
	for {
		i := bytes.Index(src, []byte("${"))
		if i < 0 {
			return names
		}
		end := bytes.IndexByte(src[i+2:], '}')
		if end < 0 {
			return names
		}
		name := string(src[i+2 : i+2+end])
		if ValidateName(name) == nil && !seen[name] && (i == 0 || src[i-1] != '$') {
			seen[name] = true
			names = append(names, name)
		}
		src = src[i+2:]
	}
}
