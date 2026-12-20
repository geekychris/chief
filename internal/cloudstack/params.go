package cloudstack

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ValidateParameters checks params against a definition's declared names
// and parameterSpec the way cloud_stack's admission does (required fields
// present, enum membership, scalar types). It also coerces obvious
// string-typed values an LLM produced ("3" for a number, "true" for a
// boolean) in place. Returns one human-readable problem per violation;
// empty means the run should be admitted.
func ValidateParameters(names []string, spec map[string]Field, params map[string]any) []string {
	var problems []string
	required := map[string]bool{}
	for _, n := range names {
		required[n] = true
	}
	for n, f := range spec {
		if f.Optional {
			delete(required, n)
		} else {
			required[n] = true
		}
	}
	keys := make([]string, 0, len(required))
	for n := range required {
		keys = append(keys, n)
	}
	sort.Strings(keys)
	for _, n := range keys {
		v, ok := params[n]
		if !ok || v == nil {
			problems = append(problems, fmt.Sprintf("parameter %q is required", n))
		}
	}
	pkeys := make([]string, 0, len(params))
	for n := range params {
		pkeys = append(pkeys, n)
	}
	sort.Strings(pkeys)
	for _, n := range pkeys {
		f, ok := spec[n]
		if !ok {
			continue // undeclared shape — accepted as-is
		}
		v := params[n]
		if v == nil {
			continue // reported above when required
		}
		cv, err := checkField(n, f, v)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		params[n] = cv
	}
	return problems
}

func checkField(path string, f Field, v any) (any, error) {
	switch f.Type {
	case "", "any":
		return v, nil
	case "string":
		s, ok := v.(string)
		if !ok {
			switch x := v.(type) {
			case float64, int, bool:
				s = fmt.Sprint(x)
			default:
				return nil, fmt.Errorf("parameter %q must be a string", path)
			}
		}
		if len(f.Enum) > 0 {
			found := false
			for _, e := range f.Enum {
				if e == s {
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("parameter %q must be one of [%s], got %q", path, strings.Join(f.Enum, ", "), s)
			}
		}
		return s, nil
	case "number":
		switch x := v.(type) {
		case float64:
			return x, nil
		case int:
			return float64(x), nil
		case string:
			n, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
			if err != nil {
				return nil, fmt.Errorf("parameter %q must be a number, got %q", path, x)
			}
			return n, nil
		}
		return nil, fmt.Errorf("parameter %q must be a number", path)
	case "boolean":
		switch x := v.(type) {
		case bool:
			return x, nil
		case string:
			b, err := strconv.ParseBool(strings.TrimSpace(x))
			if err != nil {
				return nil, fmt.Errorf("parameter %q must be a boolean, got %q", path, x)
			}
			return b, nil
		}
		return nil, fmt.Errorf("parameter %q must be a boolean", path)
	case "object":
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("parameter %q must be an object", path)
		}
		for name, sub := range f.Fields {
			sv, present := m[name]
			if !present || sv == nil {
				if !sub.Optional {
					return nil, fmt.Errorf("parameter %q is missing field %q", path, name)
				}
				continue
			}
			cv, err := checkField(path+"."+name, sub, sv)
			if err != nil {
				return nil, err
			}
			m[name] = cv
		}
		return m, nil
	case "array":
		a, ok := v.([]any)
		if !ok {
			return nil, fmt.Errorf("parameter %q must be an array", path)
		}
		if f.Items != nil {
			for i, item := range a {
				cv, err := checkField(fmt.Sprintf("%s[%d]", path, i), *f.Items, item)
				if err != nil {
					return nil, err
				}
				a[i] = cv
			}
		}
		return a, nil
	}
	return v, nil
}
