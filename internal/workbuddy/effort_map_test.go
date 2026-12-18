package workbuddy

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMapAccountEffortSnapsToAdvertisedLevels(t *testing.T) {
	deepseek := &CatalogModel{Efforts: []string{"none", "low", "high", "max"}, DefaultEffort: "high"}
	locked := &CatalogModel{Efforts: []string{"high"}}
	noDefault := &CatalogModel{Efforts: []string{"none", "max"}}
	cases := []struct {
		name    string
		model   *CatalogModel
		request string
		want    string
		ok      bool
	}{
		{"advertised", deepseek, "high", "high", true},
		{"minimal", deepseek, "minimal", "low", true},
		{"medium", deepseek, "medium", "high", true},
		{"xhigh", deepseek, "xhigh", "max", true},
		{"auto", deepseek, "auto", "high", true},
		{"adaptive", deepseek, "adaptive", "high", true},
		{"none stays", deepseek, "none", "none", true},
		{"unknown", deepseek, "ultra", "", false},
		{"locked none", locked, "none", "", false},
		{"locked max", locked, "max", "high", true},
		{"fallback highest", noDefault, "auto", "max", true},
		{"positive never snaps to none", noDefault, "low", "max", true},
		{"minimal never snaps to none", noDefault, "minimal", "max", true},
		{"empty catalog", &CatalogModel{}, "high", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := mapAccountEffort(tc.request, tc.model)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("mapAccountEffort(%q)=%q,%v want %q,%v", tc.request, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestNormalizeChatEffortWritesNestedAndRejectsConflicts(t *testing.T) {
	model := &CatalogModel{Efforts: []string{"low", "high"}, DefaultEffort: "high"}
	body := map[string]json.RawMessage{
		"reasoning": json.RawMessage(`{"effort":"medium","summary":"auto"}`),
	}
	result, err := normalizeChatEffort(body, model)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if !result.named || !result.changed {
		t.Fatalf("result=%+v, want named and changed", result)
	}
	if body["reasoning_effort"] != nil || string(body["reasoning"]) != `{"effort":"high","summary":"auto"}` {
		t.Fatalf("body=%v, want nested effort mapped and summary kept", body)
	}
	if string(result.nested) != `"high"` {
		t.Fatalf("nested=%s, want the normalized effort for promotion", result.nested)
	}
	promoted := map[string]json.RawMessage{"reasoning": json.RawMessage(`{"effort":"medium"}`)}
	if changed, err := rewriteOpenAIEffort(promoted, model, true); err != nil || !changed || string(promoted["reasoning_effort"]) != `"high"` {
		t.Fatalf("promote changed=%v err=%v body=%v, want mapped top-level effort", changed, err, promoted)
	}
	conflict := map[string]json.RawMessage{
		"reasoning_effort": json.RawMessage(`"medium"`),
		"reasoning":        json.RawMessage(`{"effort":"low"}`),
	}
	if _, err := normalizeChatEffort(conflict, model); err == nil || !strings.Contains(err.Error(), "Chat reasoning effort") {
		t.Fatalf("conflict error=%v, want invalid_request on original values", err)
	}
	unchanged := map[string]json.RawMessage{"reasoning_effort": json.RawMessage(`"high"`)}
	result, err = normalizeChatEffort(unchanged, model)
	if err != nil || !result.named || result.changed {
		t.Fatalf("unchanged result=%+v err=%v", result, err)
	}
}
