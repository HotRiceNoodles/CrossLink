package handler

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/crosslink/internal/domain"
)

// The 3B model decodes the FLAT Responses wire shape: the declared tools are
// exactly what the translator forwards.
func TestBuildResponsesToolObservation_3B_DeclaredFromParsedRequest(t *testing.T) {
	var req domain.ResponsesRequest
	if err := json.Unmarshal([]byte(`{"model":"gpt-test","tools":[
		{"type":"function","name":"get_weather","description":"lookup weather","parameters":{"type":"object"}},
		{"type":"web_search"}]}`), &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	obs := buildResponsesToolObservation(toolsetInput{keyID: 7, model: "gpt-served"}, &req, nil, nil, nil, nil)
	if obs.Protocol != "openai" || obs.Source != "proxy" || obs.Model != "gpt-served" {
		t.Fatalf("identity fields wrong: %+v", obs)
	}
	if len(obs.Declared) != 1 || obs.Declared[0].Name != "get_weather" {
		t.Fatalf("declared = %+v", obs.Declared)
	}
	if obs.Declared[0].Description != "lookup weather" || string(obs.Declared[0].SchemaRaw) != `{"type":"object"}` {
		t.Fatalf("declared detail = %+v", obs.Declared[0])
	}
}

func TestBuildResponsesToolObservation_3B_InvokedFromResponse(t *testing.T) {
	resp := &domain.ResponsesResponse{Output: []domain.ResponsesOutputItem{
		{Type: "message"},
		{Type: "function_call", Name: "exec_shell"},
		{Type: "function_call", Name: "read_file"},
		{Type: "function_call"}, // nameless skipped
	}}
	obs := buildResponsesToolObservation(toolsetInput{keyID: 7}, nil, resp, nil, nil, nil)
	if len(obs.Invoked) != 2 || obs.Invoked[0] != "exec_shell" || obs.Invoked[1] != "read_file" {
		t.Fatalf("invoked = %v", obs.Invoked)
	}
}

func TestBuildResponsesToolObservation_3B_StreamAccumulated(t *testing.T) {
	obs := buildResponsesToolObservation(toolsetInput{keyID: 7}, nil, nil, nil, nil, []string{"a", "b"})
	if len(obs.Invoked) != 2 || obs.Invoked[0] != "a" || obs.Invoked[1] != "b" {
		t.Fatalf("invoked = %v", obs.Invoked)
	}
}

func TestBuildResponsesToolObservation_3A_FlatShape(t *testing.T) {
	rawReq := []byte(`{"model":"gpt","input":"hi","tools":[
		{"type":"function","name":"flat_tool","description":"flat","parameters":{"type":"object"}},
		{"type":"function","function":{"name":"nested_tool","description":"nested"}}
	]}`)
	rawResp := []byte(`{"id":"resp_1","output":[
		{"type":"message","role":"assistant"},
		{"type":"function_call","name":"flat_tool"}
	]}`)
	obs := buildResponsesToolObservation(toolsetInput{keyID: 7}, nil, nil, rawReq, rawResp, nil)
	if len(obs.Declared) != 2 {
		t.Fatalf("declared = %+v", obs.Declared)
	}
	if obs.Declared[0].Name != "flat_tool" || obs.Declared[0].Description != "flat" {
		t.Fatalf("flat shape lost: %+v", obs.Declared[0])
	}
	if obs.Declared[1].Name != "nested_tool" || obs.Declared[1].Description != "nested" {
		t.Fatalf("nested shape lost: %+v", obs.Declared[1])
	}
	if len(obs.Invoked) != 1 || obs.Invoked[0] != "flat_tool" {
		t.Fatalf("invoked = %v", obs.Invoked)
	}
}

func TestBuildResponsesToolObservation_CacheHitSkipsInvoked(t *testing.T) {
	resp := &domain.ResponsesResponse{Output: []domain.ResponsesOutputItem{
		{Type: "function_call", Name: "exec_shell"},
	}}
	obs := buildResponsesToolObservation(toolsetInput{keyID: 7, cacheHit: true}, nil, resp, nil, nil, nil)
	if len(obs.Invoked) != 0 {
		t.Fatalf("cache replay must not count invocations, got %v", obs.Invoked)
	}
}

func TestDeclaredToolsFromResponsesRaw_MalformedAndCapped(t *testing.T) {
	if got := declaredToolsFromResponsesRaw([]byte(`{not json`)); got != nil {
		t.Fatalf("malformed body must yield nil, got %v", got)
	}
	if got := declaredToolsFromResponsesRaw([]byte(`{"input":"x"}`)); got != nil {
		t.Fatalf("no tools must yield nil, got %v", got)
	}
	// >maxDeclaredTools entries: cap enforced, unnamed entries not consumed
	// by the cap window.
	var tools string
	for i := 0; i < maxDeclaredTools+10; i++ {
		if i > 0 {
			tools += ","
		}
		tools += `{"type":"function","name":"t` + strconv.Itoa(i) + `"}`
	}
	got := declaredToolsFromResponsesRaw([]byte(`{"tools":[` + tools + `]}`))
	if len(got) != maxDeclaredTools {
		t.Fatalf("cap not enforced: %d", len(got))
	}
	if got[0].Name != "t0" || got[len(got)-1].Name != "t127" {
		t.Fatalf("cap kept wrong window: %s..%s", got[0].Name, got[len(got)-1].Name)
	}
}
