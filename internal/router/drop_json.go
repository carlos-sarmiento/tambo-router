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
	// filter, when set, selects the array elements whose relative path holds
	// exactly the filter's string value, written as [?path=value].
	filter *jsonPathFilter
}

type jsonPathFilter struct {
	path  []jsonPathSegment
	value string
}

// matches reports whether element holds the filter's string value at the
// filter's relative path.
func (f *jsonPathFilter) matches(element any) bool {
	current := element
	for _, segment := range f.path {
		switch node := current.(type) {
		case map[string]any:
			if segment.isIndex {
				return false
			}
			child, ok := node[segment.key]
			if !ok {
				return false
			}
			current = child
		case []any:
			if !segment.isIndex || segment.index >= len(node) {
				return false
			}
			current = node[segment.index]
		default:
			return false
		}
	}
	value, ok := current.(string)
	return ok && value == f.value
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

	body, err := readRequestBody(r)
	if err != nil {
		return err
	}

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

// bufferedBody is a request body Tambo already holds in memory. Keeping the
// slice lets the next body transform use it directly instead of copying up
// to TAMBO_MAX_REQUEST_BODY_BYTES once more with io.ReadAll.
type bufferedBody struct {
	*bytes.Reader
	data []byte
}

func (bufferedBody) Close() error { return nil }

func setReplayableJSONBody(r *http.Request, body []byte) {
	r.Body = bufferedBody{Reader: bytes.NewReader(body), data: body}
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	r.ContentLength = int64(len(body))
}

// readRequestBody returns the whole request body. A body that Tambo buffered
// and nobody has read yet is returned without copying; the slice must be
// treated as read-only (transforms build a new slice when they change it).
func readRequestBody(r *http.Request) ([]byte, error) {
	if b, ok := r.Body.(bufferedBody); ok && b.Len() == len(b.data) {
		return b.data, nil
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	_ = r.Body.Close()
	return body, nil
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
		if segment.isIndex || segment.filter != nil {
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
		if segment.filter != nil {
			if len(rest) == 0 {
				kept := node[:0]
				for _, child := range node {
					if !segment.filter.matches(child) {
						kept = append(kept, child)
					}
				}
				changed := len(kept) != len(node)
				*value = kept
				return changed
			}
			changed := false
			for index, child := range node {
				if segment.filter.matches(child) {
					changed = dropJSONValue(&child, rest) || changed
					node[index] = child
				}
			}
			return changed
		}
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
	if strings.HasPrefix(value, "?") {
		filter, err := parseJSONPathFilter(value[1:])
		if err != nil {
			return jsonPathSegment{}, err
		}
		return jsonPathSegment{filter: filter}, nil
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
		return jsonPathSegment{}, fmt.Errorf("bracket segment %q must be a property name, non-negative array index, wildcard, or [?path=value] filter", value)
	}
	return jsonPathSegment{index: index, isIndex: true}, nil
}

// parseJSONPathFilter parses the body of a [?path=value] segment. The path
// names one value relative to each array element, without wildcards or nested
// filters; the value is compared as an exact string and may be quoted.
func parseJSONPathFilter(body string) (*jsonPathFilter, error) {
	eq := strings.Index(body, "=")
	if eq < 0 {
		return nil, errors.New("filter must have the form [?path=value]")
	}
	segments, err := parseJSONPath(body[:eq])
	if err != nil {
		return nil, fmt.Errorf("invalid filter path: %w", err)
	}
	for _, segment := range segments {
		if segment.wildcard || segment.filter != nil {
			return nil, errors.New("filter path must name a single value")
		}
	}
	value := strings.TrimSpace(body[eq+1:])
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		value, err = unquoteJSONPathKey(value)
		if err != nil {
			return nil, err
		}
	}
	if value == "" {
		return nil, errors.New("filter value cannot be empty")
	}
	return &jsonPathFilter{path: segments, value: value}, nil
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
