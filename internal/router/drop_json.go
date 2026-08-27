package router

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

type jsonPathSegment struct {
	key      string
	index    int
	wildcard bool
	isIndex  bool
}

// DropJSONPaths removes configured fields from a JSON request body. Missing
// paths are intentionally ignored. Multipart bodies are left unchanged.
func DropJSONPaths(r *http.Request, paths []string) error {
	if len(paths) == 0 {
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
	for _, path := range paths {
		segments, err := parseJSONPath(path)
		if err != nil {
			return fmt.Errorf("invalid JSON path %q: %w", path, err)
		}
		changed = dropJSONValue(&document, segments) || changed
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

func ensureJSONEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); errors.Is(err, io.EOF) {
		return nil
	} else if err != nil {
		return fmt.Errorf("invalid JSON request body: %w", err)
	}
	return errors.New("invalid JSON request body: multiple JSON values")
}

func setReplayableJSONBody(r *http.Request, body []byte) {
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	r.ContentLength = int64(len(body))
}

func dropJSONValue(value *any, segments []jsonPathSegment) bool {
	if len(segments) == 0 {
		return false
	}
	segment := segments[0]
	rest := segments[1:]

	switch node := (*value).(type) {
	case map[string]any:
		if segment.wildcard {
			if len(rest) == 0 {
				changed := len(node) > 0
				clear(node)
				return changed
			}
			changed := false
			for key, child := range node {
				changed = dropJSONValue(&child, rest) || changed
				node[key] = child
			}
			return changed
		}
		if segment.isIndex {
			return false
		}
		child, ok := node[segment.key]
		if !ok {
			return false
		}
		if len(rest) == 0 {
			delete(node, segment.key)
			return true
		}
		changed := dropJSONValue(&child, rest)
		node[segment.key] = child
		return changed
	case []any:
		if segment.wildcard {
			if len(rest) == 0 {
				changed := len(node) > 0
				*value = node[:0]
				return changed
			}
			changed := false
			for index, child := range node {
				changed = dropJSONValue(&child, rest) || changed
				node[index] = child
			}
			return changed
		}
		if !segment.isIndex || segment.index < 0 || segment.index >= len(node) {
			return false
		}
		if len(rest) == 0 {
			*value = append(node[:segment.index], node[segment.index+1:]...)
			return true
		}
		child := node[segment.index]
		changed := dropJSONValue(&child, rest)
		node[segment.index] = child
		return changed
	}
	return false
}

func parseJSONPath(path string) ([]jsonPathSegment, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("path is empty")
	}
	position := 0
	if path[0] == '$' {
		position++
		if position == len(path) {
			return nil, errors.New("the document root cannot be dropped")
		}
	}

	segments := make([]jsonPathSegment, 0, 4)
	for position < len(path) {
		switch path[position] {
		case '.':
			position++
			start := position
			for position < len(path) && path[position] != '.' && path[position] != '[' {
				position++
			}
			if start == position {
				return nil, errors.New("empty property segment")
			}
			segments = append(segments, propertySegment(path[start:position]))
		case '[':
			end, err := findJSONPathBracket(path, position)
			if err != nil {
				return nil, err
			}
			segment, err := parseJSONPathBracket(path[position+1 : end])
			if err != nil {
				return nil, err
			}
			segments = append(segments, segment)
			position = end + 1
		default:
			if position != 0 {
				return nil, fmt.Errorf("expected '.' or '[' at character %d", position+1)
			}
			start := position
			for position < len(path) && path[position] != '.' && path[position] != '[' {
				position++
			}
			segments = append(segments, propertySegment(path[start:position]))
		}
	}
	if len(segments) == 0 {
		return nil, errors.New("path has no segments")
	}
	return segments, nil
}

func propertySegment(value string) jsonPathSegment {
	if value == "*" {
		return jsonPathSegment{wildcard: true}
	}
	return jsonPathSegment{key: value}
}

func findJSONPathBracket(path string, start int) (int, error) {
	quote := byte(0)
	escaped := false
	for position := start + 1; position < len(path); position++ {
		char := path[position]
		if escaped {
			escaped = false
			continue
		}
		if char == '\\' && quote != 0 {
			escaped = true
			continue
		}
		if quote != 0 {
			if char == quote {
				quote = 0
			}
			continue
		}
		if char == '\'' || char == '"' {
			quote = char
			continue
		}
		if char == ']' {
			return position, nil
		}
	}
	return 0, errors.New("unterminated bracket segment")
}

func parseJSONPathBracket(value string) (jsonPathSegment, error) {
	value = strings.TrimSpace(value)
	if value == "*" {
		return jsonPathSegment{wildcard: true}, nil
	}
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		key, err := unquoteJSONPathKey(value)
		if err != nil {
			return jsonPathSegment{}, err
		}
		if key == "" {
			return jsonPathSegment{}, errors.New("empty property segment")
		}
		return jsonPathSegment{key: key}, nil
	}
	index, err := strconv.Atoi(value)
	if err != nil || index < 0 {
		return jsonPathSegment{}, fmt.Errorf("bracket segment %q must be a property name, non-negative array index, or wildcard", value)
	}
	return jsonPathSegment{index: index, isIndex: true}, nil
}

func unquoteJSONPathKey(value string) (string, error) {
	if value[0] == '"' {
		key, err := strconv.Unquote(value)
		if err != nil {
			return "", fmt.Errorf("invalid quoted property: %w", err)
		}
		return key, nil
	}
	var key strings.Builder
	for position := 1; position < len(value)-1; position++ {
		if value[position] == '\\' {
			position++
			if position >= len(value)-1 {
				return "", errors.New("invalid escape in quoted property")
			}
		}
		key.WriteByte(value[position])
	}
	return key.String(), nil
}
