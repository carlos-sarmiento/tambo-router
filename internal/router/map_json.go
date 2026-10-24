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

// JSONValueMap replaces one exact string value with another at a JSON path.
type JSONValueMap struct {
	Path string `json:"path"`
	From string `json:"from"`
	To   string `json:"to"`
}

// MapJSONValues rewrites configured string values in a JSON request body.
// Paths that are absent, or whose value is not the exact From string, are
// intentionally left unchanged. Multipart bodies are left unchanged.
func MapJSONValues(r *http.Request, mappings []JSONValueMap) error {
	if len(mappings) == 0 {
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
	for _, mapping := range mappings {
		segments, err := parseJSONPath(mapping.Path)
		if err != nil {
			return fmt.Errorf("invalid JSON path %q: %w", mapping.Path, err)
		}
		changed = mapJSONValue(&document, segments, mapping.From, mapping.To) || changed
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

func mapJSONValue(value *any, segments []jsonPathSegment, from, to string) bool {
	if len(segments) == 0 {
		if current, ok := (*value).(string); ok && current == from {
			*value = to
			return true
		}
		return false
	}
	segment := segments[0]
	rest := segments[1:]

	switch node := (*value).(type) {
	case map[string]any:
		if segment.wildcard {
			changed := false
			for key, child := range node {
				changed = mapJSONValue(&child, rest, from, to) || changed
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
		changed := mapJSONValue(&child, rest, from, to)
		node[segment.key] = child
		return changed
	case []any:
		if segment.wildcard || segment.filter != nil {
			changed := false
			for index, child := range node {
				if segment.filter != nil && !segment.filter.matches(child) {
					continue
				}
				changed = mapJSONValue(&child, rest, from, to) || changed
				node[index] = child
			}
			return changed
		}
		if !segment.isIndex || segment.index < 0 || segment.index >= len(node) {
			return false
		}
		child := node[segment.index]
		changed := mapJSONValue(&child, rest, from, to)
		node[segment.index] = child
		return changed
	}
	return false
}

// parseMapJSONValues parses the comma-separated `path:from=to` entries of the
// tambo.map_json_values label.
func parseMapJSONValues(value string) ([]JSONValueMap, error) {
	entries := parseCommaSeparated(value, func(value string) string { return value })
	mappings := make([]JSONValueMap, 0, len(entries))
	for _, entry := range entries {
		mapping, err := parseMapJSONValue(entry)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", entry, err)
		}
		mappings = append(mappings, mapping)
	}
	return mappings, nil
}

func parseMapJSONValue(entry string) (JSONValueMap, error) {
	eq := strings.LastIndex(entry, "=")
	if eq < 0 {
		return JSONValueMap{}, errors.New("entry must have the form path:from=to")
	}
	sep := strings.LastIndex(entry[:eq], ":")
	if sep < 0 {
		return JSONValueMap{}, errors.New("entry must have the form path:from=to")
	}
	mapping := JSONValueMap{
		Path: strings.TrimSpace(entry[:sep]),
		From: entry[sep+1 : eq],
		To:   entry[eq+1:],
	}
	if mapping.From == "" {
		return JSONValueMap{}, errors.New("the from value cannot be empty")
	}
	if _, err := parseJSONPath(mapping.Path); err != nil {
		return JSONValueMap{}, err
	}
	return mapping, nil
}
