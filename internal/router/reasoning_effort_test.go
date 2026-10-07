package router

import (
	"reflect"
	"testing"
)

func TestReasoningEffortLabelValues(t *testing.T) {
	for _, tc := range []struct {
		label string
		want  []string
	}{
		{"", nil},
		{" , ", nil},
		{" OFF, none,low, LOW, medium, xhigh, ", []string{"none", "low", "medium", "xhigh"}},
		{"none,minimal,low,medium,high,xhigh,max,default", []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "default"}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			got, err := parseReasoningEffort(tc.label)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %#v, %v; want %#v", got, err, tc.want)
			}
		})
	}
}

func TestReasoningEffortLabelDoesNotMutateRequestMappings(t *testing.T) {
	snapshot := BuildSnapshot([]Container{{Name: "backend", Labels: typedLabels(map[string]string{
		LabelReasoningEffort: "off,low,high",
		LabelMapJSON:         "reasoning.effort:high=xhigh",
	})}})
	for id, route := range snapshot.Routes {
		want := []JSONValueMap{{Path: "reasoning.effort", From: "high", To: "xhigh"}}
		if !reflect.DeepEqual(route.MapJSON, want) {
			t.Fatalf("%s mappings = %#v, want %#v", id, route.MapJSON, want)
		}
	}
}

func TestReasoningEffortDisabledAndUnsetLabels(t *testing.T) {
	for _, label := range []string{"none", "off", "OFF,none"} {
		t.Run(label, func(t *testing.T) {
			snapshot := BuildSnapshot([]Container{{Name: "backend", Labels: typedLabels(map[string]string{LabelReasoningEffort: label})}})
			for id, route := range snapshot.Routes {
				entry := map[string]any{"reasoning": true, "reasoning_options": []any{map[string]any{"type": "toggle"}}, "limit": map[string]any{"context": 262144}}
				applyModelType(entry, route)
				if entry["reasoning"] != false || entry["reasoning_options"] != nil || entry["limit"] == nil {
					t.Fatalf("%s disabled metadata = %#v", id, entry)
				}
			}
		})
	}
	for _, label := range []string{"", " , ", "low,invalid"} {
		t.Run(label, func(t *testing.T) {
			snapshot := BuildSnapshot([]Container{{Name: "backend", Labels: typedLabels(map[string]string{LabelReasoningEffort: label})}})
			for id, route := range snapshot.Routes {
				entry := map[string]any{"reasoning": nil, "reasoning_options": []any{map[string]any{"type": "toggle"}}}
				want := roundTrip(t, entry)
				applyModelType(entry, route)
				if !reflect.DeepEqual(roundTrip(t, entry), want) {
					t.Fatalf("%s unset/invalid label changed source metadata: %#v", id, entry)
				}
			}
		})
	}
}
