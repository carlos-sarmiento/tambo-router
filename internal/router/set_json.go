package router

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
)

// JSONValueSet assigns a JSON value to a property at a JSON path.
type JSONValueSet struct {
	Path  string          `json:"path"`
	Value json.RawMessage `json:"value"`
}

// SetJSONValues assigns configured values in a JSON request body. The final
// path segment names a property: it is created or replaced on every object the
// rest of the path reaches. Paths whose parent is absent are left unchanged,
// as are multipart bodies.
func SetJSONValues(r *http.Request, sets []JSONValueSet) error {
	if len(sets) == 0 {
		return nil
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if strings.HasPrefix(mediaType, "multipart/") {
		return nil
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	_ = r.Body.Close()

	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var document any
	if err := decoder.Decode(&document); err != nil {
		return fmt.Errorf("invalid JSON request body: %w", err)
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return err
	}

	changed := false
	for _, set := range sets {
		segments, err := parseSetJSONPath(set.Path)
		if err != nil {
			return fmt.Errorf("invalid JSON path %q: %w", set.Path, err)
		}
		value, err := decodeSetJSONValue(set.Value)
		if err != nil {
			return fmt.Errorf("invalid JSON value for %q: %w", set.Path, err)
		}
		changed = setJSONValue(&document, segments, value) || changed
	}
	if !changed {
		setReplayableJSONBody(r, body)
		return nil
	}

	rewritten, err := json.Marshal(document)
	if err != nil {
		return err
	}
	setReplayableJSONBody(r, rewritten)
	return nil
}

func setJSONValue(value *any, segments []jsonPathSegment, assigned any) bool {
	segment := segments[0]
	rest := segments[1:]

	switch node := (*value).(type) {
	case map[string]any:
		if len(rest) == 0 {
			if current, ok := node[segment.key]; ok && jsonValuesEqual(current, assigned) {
				return false
			}
			node[segment.key] = assigned
			return true
		}
		if segment.wildcard {
			changed := false
			for key, child := range node {
				changed = setJSONValue(&child, rest, assigned) || changed
				node[key] = child
			}
			return changed
		}
		if segment.isIndex || segment.filter != nil {
			return false
		}
		child, ok := node[segment.key]
		if !ok {
			return false
		}
		changed := setJSONValue(&child, rest, assigned)
		node[segment.key] = child
		return changed
	case []any:
		if len(rest) == 0 {
			return false
		}
		if segment.wildcard || segment.filter != nil {
			changed := false
			for index, child := range node {
				if segment.filter != nil && !segment.filter.matches(child) {
					continue
				}
				changed = setJSONValue(&child, rest, assigned) || changed
				node[index] = child
			}
			return changed
		}
		if !segment.isIndex || segment.index < 0 || segment.index >= len(node) {
			return false
		}
		child := node[segment.index]
		changed := setJSONValue(&child, rest, assigned)
		node[segment.index] = child
		return changed
	}
	return false
}

func jsonValuesEqual(a, b any) bool {
	left, err := json.Marshal(a)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return bytes.Equal(left, right)
}

// parseSetJSONPath parses a set path, whose final segment must name a property.
func parseSetJSONPath(path string) ([]jsonPathSegment, error) {
	segments, err := parseJSONPath(path)
	if err != nil {
		return nil, err
	}
	last := segments[len(segments)-1]
	if last.wildcard || last.isIndex || last.filter != nil {
		return nil, errors.New("the final segment must name a property")
	}
	return segments, nil
}

func decodeSetJSONValue(raw json.RawMessage) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return nil, errors.New("value must be a single JSON value")
	}
	return value, nil
}

// parseSetJSONValues parses the comma-separated `path=value` entries of the
// tambo.set_json_values label. Each value is a JSON literal: true, false,
// null, a number, or a double-quoted string.
func parseSetJSONValues(value string) ([]JSONValueSet, error) {
	entries := parseCommaSeparated(value, func(value string) string { return value })
	sets := make([]JSONValueSet, 0, len(entries))
	for _, entry := range entries {
		set, err := parseSetJSONValue(entry)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", entry, err)
		}
		sets = append(sets, set)
	}
	return sets, nil
}

func parseSetJSONValue(entry string) (JSONValueSet, error) {
	eq := firstTopLevelEquals(entry)
	if eq < 0 {
		return JSONValueSet{}, errors.New("entry must have the form path=value")
	}
	set := JSONValueSet{
		Path:  strings.TrimSpace(entry[:eq]),
		Value: json.RawMessage(strings.TrimSpace(entry[eq+1:])),
	}
	if _, err := parseSetJSONPath(set.Path); err != nil {
		return JSONValueSet{}, err
	}
	if _, err := decodeSetJSONValue(set.Value); err != nil {
		return JSONValueSet{}, fmt.Errorf("value must be a JSON literal: %w", err)
	}
	return set, nil
}

// firstTopLevelEquals returns the index of the first '=' outside brackets, so
// filter segments such as [?name=run_code] stay part of the path and a quoted
// string value may itself contain '='.
func firstTopLevelEquals(entry string) int {
	depth := 0
	quote := byte(0)
	escaped := false
	for position := 0; position < len(entry); position++ {
		char := entry[position]
		if escaped {
			escaped = false
			continue
		}
		if quote != 0 {
			if char == '\\' {
				escaped = true
			} else if char == quote {
				quote = 0
			}
			continue
		}
		switch char {
		case '\'', '"':
			if depth > 0 {
				quote = char
			}
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
			}
		case '=':
			if depth == 0 {
				return position
			}
		}
	}
	return -1
}
