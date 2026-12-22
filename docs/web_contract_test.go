package docs_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
)

// These are static contract checks, not tests of the HTTP service or a complete
// OpenAPI/JSON Schema validator. Keep the supported subset explicit below.
func loadContractJSON(t *testing.T, name string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	value, err := decodeContractJSON(data)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return contractObject(t, value)
}

func decodeContractJSON(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("expected one JSON value, got trailing data: %v", err)
	}
	return value, nil
}

func contractObject(t *testing.T, value any) map[string]any {
	t.Helper()
	object, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("expected object, got %T", value)
	}
	return object
}

func contractArray(t *testing.T, value any) []any {
	t.Helper()
	array, ok := value.([]any)
	if !ok {
		t.Fatalf("expected array, got %T", value)
	}
	return array
}

func resolveContractRef(root map[string]any, ref string) (map[string]any, error) {
	if !strings.HasPrefix(ref, "#/") {
		return nil, fmt.Errorf("only local references supported: %s", ref)
	}
	var value any = root
	for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		object, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid reference: %s", ref)
		}
		value, ok = object[part]
		if !ok {
			return nil, fmt.Errorf("missing reference: %s", ref)
		}
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("reference is not object: %s", ref)
	}
	return object, nil
}

func walkContract(value any, visit func(map[string]any)) {
	switch node := value.(type) {
	case map[string]any:
		visit(node)
		for _, child := range node {
			walkContract(child, visit)
		}
	case []any:
		for _, child := range node {
			walkContract(child, visit)
		}
	}
}

func TestWebOpenAPIStructure(t *testing.T) {
	root := loadContractJSON(t, "web-openapi.json")
	if root["openapi"] != "3.1.0" {
		t.Fatal("expected OpenAPI 3.1.0")
	}
	walkContract(root, func(node map[string]any) {
		if ref, ok := node["$ref"].(string); ok {
			if _, err := resolveContractRef(root, ref); err != nil {
				t.Error(err)
			}
		}
		if pattern, ok := node["pattern"].(string); ok {
			if _, err := regexp.Compile(pattern); err != nil {
				t.Errorf("invalid pattern %q: %v", pattern, err)
			}
		}
	})
	security := contractArray(t, root["security"])
	if len(security) != 1 || !reflect.DeepEqual(security[0], map[string]any{"WebSession": []any{}}) {
		t.Fatal("all operations must inherit verified session authentication")
	}
	operations := contractOperations(t, root)
	want := []string{"cancelRun", "confirmExpenseSubmission", "confirmHotelBooking", "createSession", "deleteEmptySession", "downloadRunOutput", "getAuthSession", "getExpenseSubmission", "getHotelBooking", "getRun", "listCorpora", "listEvents", "listExpenseCases", "listRuns", "listSessions", "prepareExpenseSubmission", "prepareHotelBooking", "reconcileExpenseSubmission", "reconcileHotelBooking", "streamSession", "submitExpenseSubmission", "submitHotelBooking", "submitRun"}
	var got []string
	for id, operation := range operations {
		got = append(got, id)
		responses := contractObject(t, operation["responses"])
		statuses := []string{"400", "401", "405", "429", "500", "503"}
		if id == "getAuthSession" {
			statuses = []string{"200", "401", "405"}
		}
		for _, status := range statuses {
			if responses[status] == nil {
				t.Errorf("%s missing response %s", id, status)
			}
		}
		if _, overrides := operation["security"]; overrides {
			t.Errorf("%s must not override global authentication", id)
		}
		mockWrite := (strings.HasSuffix(id, "HotelBooking") || strings.HasSuffix(id, "ExpenseSubmission")) && !strings.HasPrefix(id, "get")
		if id == "createSession" || id == "submitRun" || id == "cancelRun" || id == "deleteEmptySession" || mockWrite {
			parameters := contractArray(t, operation["parameters"])
			if !hasContractParameter(t, root, parameters, "X-CSRF-Token") {
				t.Errorf("%s missing required CSRF", id)
			}
			if (id == "createSession" || id == "submitRun") && !hasContractParameter(t, root, parameters, "Idempotency-Key") {
				t.Errorf("%s missing idempotency key", id)
			}
		}
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("operations=%v, want %v", got, want)
	}
}

func contractOperations(t *testing.T, root map[string]any) map[string]map[string]any {
	t.Helper()
	operations := make(map[string]map[string]any)
	for path, value := range contractObject(t, root["paths"]) {
		item := contractObject(t, value)
		for _, method := range []string{"get", "post", "delete"} {
			if value, exists := item[method]; exists {
				operation := contractObject(t, value)
				id, ok := operation["operationId"].(string)
				if !ok || id == "" || operations[id] != nil {
					t.Fatalf("missing/duplicate operation ID at %s %s", method, path)
				}
				operations[id] = operation
			}
		}
	}
	return operations
}

func hasContractParameter(t *testing.T, root map[string]any, parameters []any, name string) bool {
	t.Helper()
	for _, value := range parameters {
		parameter := contractObject(t, value)
		if ref, ok := parameter["$ref"].(string); ok {
			var err error
			parameter, err = resolveContractRef(root, ref)
			if err != nil {
				t.Fatal(err)
			}
		}
		if parameter["name"] == name && parameter["in"] == "header" && parameter["required"] == true {
			return true
		}
	}
	return false
}

func TestWebContractSchemaCases(t *testing.T) {
	root := loadContractJSON(t, "web-openapi.json")
	fixtures := loadContractJSON(t, "web-contract-cases.json")
	seen := make(map[string]bool)
	for _, value := range contractArray(t, fixtures["schema_cases"]) {
		fixture := contractObject(t, value)
		name, ok := fixture["name"].(string)
		if !ok || name == "" || seen[name] {
			t.Fatal("missing or duplicate schema fixture name")
		}
		seen[name] = true
		t.Run(name, func(t *testing.T) {
			schemaName, ok := fixture["schema"].(string)
			if !ok {
				t.Fatal("missing fixture schema")
			}
			schema, err := resolveContractRef(root, "#/components/schemas/"+schemaName)
			if err != nil {
				t.Fatal(err)
			}
			wantValid, ok := fixture["valid"].(bool)
			if !ok {
				t.Fatal("missing fixture validity")
			}
			err = validateContractValue(root, schema, fixture["value"])
			if (err == nil) != wantValid {
				t.Fatalf("valid=%v, want=%v: %v", err == nil, wantValid, err)
			}
		})
	}
	if len(seen) < 30 {
		t.Fatal("expected success and failure examples, not a success-only contract")
	}
	// Validate examples beside their schemas, including shared error responses.
	walkContract(root, func(node map[string]any) {
		schema, ok := node["schema"].(map[string]any)
		if !ok {
			return
		}
		if example, exists := node["example"]; exists {
			if err := validateContractValue(root, schema, example); err != nil {
				t.Errorf("inline example: %v", err)
			}
		}
		if examples, ok := node["examples"].(map[string]any); ok {
			for name, value := range examples {
				example := contractObject(t, value)
				if err := validateContractValue(root, schema, example["value"]); err != nil {
					t.Errorf("example %s: %v", name, err)
				}
			}
		}
	})
}

// Supported subset: local $ref, type (including nullable arrays), const, enum,
// oneOf, required, properties, additionalProperties=false, array items/length,
// string length/pattern/date-time, numeric bounds, and explicit int64/nonblank
// extensions. This is deliberately not advertised as general schema validation.
func validateContractValue(root, schema map[string]any, value any) error {
	if ref, ok := schema["$ref"].(string); ok {
		target, err := resolveContractRef(root, ref)
		if err != nil {
			return err
		}
		if err := validateContractValue(root, target, value); err != nil {
			return err
		}
	}
	if kind, exists := schema["type"]; exists {
		matches := false
		switch kinds := kind.(type) {
		case string:
			matches = contractTypeMatches(kinds, value)
		case []any:
			for _, item := range kinds {
				text, _ := item.(string)
				matches = matches || contractTypeMatches(text, value)
			}
		}
		if !matches {
			return fmt.Errorf("type %v does not accept %T", kind, value)
		}
	}
	if constant, exists := schema["const"]; exists && !reflect.DeepEqual(constant, value) {
		return fmt.Errorf("value differs from const %v", constant)
	}
	if enumeration, ok := schema["enum"].([]any); ok {
		found := false
		for _, candidate := range enumeration {
			found = found || reflect.DeepEqual(candidate, value)
		}
		if !found {
			return fmt.Errorf("value not in enum")
		}
	}
	if variants, ok := schema["oneOf"].([]any); ok {
		matches := 0
		for _, variant := range variants {
			branch, ok := variant.(map[string]any)
			if !ok {
				return fmt.Errorf("invalid oneOf branch")
			}
			if validateContractValue(root, branch, value) == nil {
				matches++
			}
		}
		if matches != 1 {
			return fmt.Errorf("oneOf matched %d branches", matches)
		}
	}
	if object, ok := value.(map[string]any); ok {
		properties, _ := schema["properties"].(map[string]any)
		if required, ok := schema["required"].([]any); ok {
			for _, field := range required {
				name, ok := field.(string)
				if !ok {
					return fmt.Errorf("invalid required field")
				}
				if _, exists := object[name]; !exists {
					return fmt.Errorf("missing %s", name)
				}
			}
		}
		for name, member := range object {
			property, exists := properties[name]
			if !exists {
				if schema["additionalProperties"] == false {
					return fmt.Errorf("unexpected field %s", name)
				}
				continue
			}
			if allowed, ok := property.(bool); ok {
				if !allowed {
					return fmt.Errorf("forbidden field %s", name)
				}
				continue
			}
			child, ok := property.(map[string]any)
			if !ok {
				return fmt.Errorf("invalid property %s", name)
			}
			if err := validateContractValue(root, child, member); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	}
	if array, ok := value.([]any); ok {
		if err := contractBounds(schema, float64(len(array)), "minItems", "maxItems"); err != nil {
			return err
		}
		if child, ok := schema["items"].(map[string]any); ok {
			for _, item := range array {
				if err := validateContractValue(root, child, item); err != nil {
					return err
				}
			}
		}
	}
	if text, ok := value.(string); ok {
		if err := contractBounds(schema, float64(utf8.RuneCountInString(text)), "minLength", "maxLength"); err != nil {
			return err
		}
		if pattern, ok := schema["pattern"].(string); ok {
			matched, err := regexp.MatchString(pattern, text)
			if err != nil || !matched {
				return fmt.Errorf("pattern %q rejected value", pattern)
			}
		}
		if err := contractBounds(schema, float64(len(text)), "x-min-utf8-bytes", "x-max-utf8-bytes"); err != nil {
			return err
		}
		if schema["x-non-blank"] == true && strings.TrimSpace(text) == "" {
			return fmt.Errorf("blank Unicode prompt")
		}
		if schema["x-int64-string"] == true {
			if _, err := strconv.ParseInt(text, 10, 64); err != nil {
				return fmt.Errorf("int64 string: %w", err)
			}
		}
		if schema["format"] == "date-time" {
			if _, err := time.Parse(time.RFC3339Nano, text); err != nil {
				return fmt.Errorf("invalid timestamp: %w", err)
			}
		}
	}
	if number, ok := value.(json.Number); ok {
		parsed, err := number.Float64()
		if err != nil || math.IsInf(parsed, 0) || math.IsNaN(parsed) {
			return fmt.Errorf("invalid finite number")
		}
		if err := contractBounds(schema, parsed, "minimum", "maximum"); err != nil {
			return err
		}
	}
	return nil
}

func contractTypeMatches(kind string, value any) bool {
	switch kind {
	case "null":
		return value == nil
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "integer", "number":
		number, ok := value.(json.Number)
		if !ok {
			return false
		}
		parsed, err := number.Float64()
		return err == nil && !math.IsInf(parsed, 0) && !math.IsNaN(parsed) && (kind == "number" || math.Trunc(parsed) == parsed)
	default:
		return false
	}
}

func contractBounds(schema map[string]any, value float64, minimum, maximum string) error {
	if number, ok := schema[minimum].(json.Number); ok {
		bound, err := number.Float64()
		if err != nil || value < bound {
			return fmt.Errorf("below %s", minimum)
		}
	}
	if number, ok := schema[maximum].(json.Number); ok {
		bound, err := number.Float64()
		if err != nil || value > bound {
			return fmt.Errorf("above %s", maximum)
		}
	}
	return nil
}

func TestWebContractPublicFieldsAndStates(t *testing.T) {
	root := loadContractJSON(t, "web-openapi.json")
	fields := map[string][]string{
		"Session":         {"conversation_id", "corpus", "created_at", "id", "mode", "recovery_required", "restart_from_run_id"},
		"AuthSession":     {"business_auto", "csrf_token", "expense_submission", "hotel_booking"},
		"SubmissionRef":   {"id", "snapshot", "version"},
		"BusinessResult":  {"capability", "capability_version", "data", "kind", "schema_version"},
		"ExpenseCase":     {"display_name", "selection_ref"},
		"ExpenseEvidence": {"line", "ref"},
		"Run":             {"created_at", "event_range", "finished_at", "id", "reason", "recorded_usage", "session_id", "started_at", "status", "version"},
		"ToolCall":        {"call_id", "name", "status"},
		"ToolResultData":  {"call_id", "error_kind", "name", "status"},
		"PublicEvent":     {"data", "run_id", "seq", "ts", "type"},
		"Checkpoint":      {"next_seq"},
	}
	for name, want := range fields {
		schema, err := resolveContractRef(root, "#/components/schemas/"+name)
		if err != nil {
			t.Fatal(err)
		}
		if schema["additionalProperties"] != false {
			t.Errorf("%s must deny unknown fields", name)
		}
		var got []string
		for field := range contractObject(t, schema["properties"]) {
			got = append(got, field)
		}
		sort.Strings(got)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s public fields=%v, want %v; update security cases before exposing more fields", name, got, want)
		}
	}
	transitions := contractObject(t, root["x-run-transitions"])
	wantTransitions := map[string][]any{
		"queued":           {"running", "canceled"},
		"running":          {"cancel_requested", "succeeded", "failed", "interrupted"},
		"cancel_requested": {"succeeded", "failed", "canceled", "interrupted"},
		"succeeded":        {}, "failed": {}, "canceled": {}, "interrupted": {},
	}
	if len(transitions) != len(wantTransitions) {
		t.Fatal("run states changed without updating contract tests")
	}
	for state, want := range wantTransitions {
		if !reflect.DeepEqual(transitions[state], want) {
			t.Errorf("%s transitions=%v, want %v", state, transitions[state], want)
		}
	}
	kinds, err := resolveContractRef(root, "#/components/schemas/SafeErrorKind")
	if err != nil {
		t.Fatal(err)
	}
	enumeration := contractArray(t, kinds["enum"])
	if len(enumeration) != 12 {
		t.Fatal("closed error set changed; update design constraints and safe projection")
	}
	for _, value := range enumeration {
		text, ok := value.(string)
		if !ok || !errkind.Kind(text).Valid() {
			t.Errorf("public error kind %v is not in kernel closed set", value)
		}
	}
}

func TestWebContractHTTPAcceptanceInputs(t *testing.T) {
	root := loadContractJSON(t, "web-openapi.json")
	fixtures := loadContractJSON(t, "web-contract-cases.json")
	operations := contractOperations(t, root)
	seen := make(map[string]bool)
	for _, value := range contractArray(t, fixtures["http_cases"]) {
		fixture := contractObject(t, value)
		name, ok := fixture["name"].(string)
		if !ok || name == "" || seen[name] {
			t.Fatal("missing or duplicate HTTP case name")
		}
		seen[name] = true
		id, _ := fixture["operation"].(string)
		operation := operations[id]
		if operation == nil {
			t.Fatalf("%s references missing operation %s", name, id)
		}
		status, _ := fixture["expected_status"].(string)
		response, exists := contractObject(t, operation["responses"])[status]
		if !exists {
			t.Fatalf("%s response %s not in %s", name, status, id)
		}
		if code, ok := fixture["expected_code"].(string); ok {
			object := contractObject(t, response)
			if ref, ok := object["$ref"].(string); ok {
				var err error
				object, err = resolveContractRef(root, ref)
				if err != nil {
					t.Fatal(err)
				}
			}
			description, _ := object["description"].(string)
			if !strings.Contains(description, code) {
				t.Errorf("%s code %s not documented for status %s", name, code, status)
			}
		}
		if fixture["setup"] == "" || fixture["assert"] == "" {
			t.Errorf("%s missing acceptance context", name)
		}
	}
	// This verifies fixture consistency only; it does not send HTTP requests.
	for _, required := range []string{"submission_revoked", "submission_legacy", "submission_amount", "submission_duplicate", "submission_unknown", "booking_legacy", "booking_stale", "booking_unknown", "booking_no_receipt", "booking_owner", "cross_user_history", "archived_history", "archived_stream", "private_artifact_denial", "download_owned_output", "download_expired", "download_revoked", "download_changed_snapshot", "download_quota", "raw_metadata_filtered", "recovery_blocks_new_key", "restart_missing_snapshot", "end_event_waits_for_finalization"} {
		if !seen[required] {
			t.Errorf("missing required acceptance case %s", required)
		}
	}
}

func TestWebContractSSEFrames(t *testing.T) {
	root := loadContractJSON(t, "web-openapi.json")
	frames := contractObject(t, root["x-sse-frames"])
	if len(frames) != 6 {
		t.Fatal("SSE frame set changed; update replay cases")
	}
	for _, name := range []string{"run_state", "run_sync", "reply_delta", "stream_error"} {
		if contractObject(t, frames[name])["id"] != nil {
			t.Errorf("%s must not advance content Last-Event-ID", name)
		}
	}
	operations := contractOperations(t, root)
	responses := contractObject(t, operations["streamSession"]["responses"])
	content := contractObject(t, contractObject(t, responses["200"])["content"])
	media := contractObject(t, content["text/event-stream"])
	example, ok := media["example"].(string)
	if !ok {
		t.Fatal("missing SSE wire example")
	}
	for _, block := range strings.Split(strings.TrimSpace(example), "\n\n") {
		var event, id, data string
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "event: "):
				event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "id: "):
				id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				data = strings.TrimPrefix(line, "data: ")
			}
		}
		frame := contractObject(t, frames[event])
		ref, _ := frame["schema"].(string)
		schema, err := resolveContractRef(root, ref)
		if err != nil {
			t.Fatal(err)
		}
		value, err := decodeContractJSON([]byte(data))
		if err != nil {
			t.Fatal(err)
		}
		if err := validateContractValue(root, schema, value); err != nil {
			t.Fatalf("%s frame: %v", event, err)
		}
		object := contractObject(t, value)
		switch event {
		case "content":
			if id != "s_demo0001:"+object["seq"].(string) {
				t.Fatal("content example ID does not match source seq")
			}
		case "checkpoint":
			if id != "s_demo0001:"+object["next_seq"].(string) {
				t.Fatal("checkpoint example ID does not match scanned seq")
			}
		}
	}
}

func TestWebContractRecordedUsageExamples(t *testing.T) {
	root := loadContractJSON(t, "web-openapi.json")
	fixtures := loadContractJSON(t, "web-contract-cases.json")
	usageSchema, err := resolveContractRef(root, "#/components/schemas/RecordedUsage")
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range contractArray(t, fixtures["usage_cases"]) {
		fixture := contractObject(t, value)
		name, _ := fixture["name"].(string)
		t.Run(name, func(t *testing.T) {
			events := contractArray(t, fixture["events"])
			for i, value := range events {
				if fixtureInt(t, contractObject(t, value)["seq"]) != int64(i+1) {
					t.Fatal("raw event fixture must retain continuous seq")
				}
			}
			var previousEnd int64
			for _, value := range contractArray(t, fixture["runs"]) {
				run := contractObject(t, value)
				before := fixtureInt(t, run["before_seq"])
				start := fixtureInt(t, run["start_seq"])
				end := fixtureInt(t, run["end_seq"])
				if start != before+1 || start <= previousEnd || end < start || end > int64(len(events)) {
					t.Fatal("invalid/overlapping run interval fixture")
				}
				previousEnd = end
				var prompt, completion int64
				found := false
				for _, value := range events {
					event := contractObject(t, value)
					seq := fixtureInt(t, event["seq"])
					if seq < start || seq > end || event["type"] != "assistant/message" {
						continue
					}
					if usage, ok := event["usage"].(map[string]any); ok {
						prompt += fixtureInt(t, usage["prompt_tokens"])
						completion += fixtureInt(t, usage["completion_tokens"])
						found = true
					}
				}
				got := map[string]any{"prompt_tokens": nil, "completion_tokens": nil, "completeness": "unknown"}
				if found {
					got = map[string]any{"prompt_tokens": json.Number(strconv.FormatInt(prompt, 10)), "completion_tokens": json.Number(strconv.FormatInt(completion, 10)), "completeness": "partial"}
				}
				if !reflect.DeepEqual(got, run["expected"]) {
					t.Fatalf("interval [%d,%d] recorded usage=%v, want %v", start, end, got, run["expected"])
				}
				if err := validateContractValue(root, usageSchema, got); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func fixtureInt(t *testing.T, value any) int64 {
	t.Helper()
	number, ok := value.(json.Number)
	if !ok {
		t.Fatalf("expected fixture integer, got %T", value)
	}
	parsed, err := number.Int64()
	if err != nil || parsed < 0 {
		t.Fatalf("invalid nonnegative fixture integer %v: %v", number, err)
	}
	return parsed
}
