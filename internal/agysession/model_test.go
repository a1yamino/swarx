package agysession

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/testutil"
)

func TestCurrentModelUsesCallingToolStep(t *testing.T) {
	dataDir := t.TempDir()
	const conversation = "4a0d67ac-c7b9-4bca-a6d1-d1ff0360cc8d"
	logDir := filepath.Join(dataDir, "brain", conversation, ".system_generated", "logs")
	testutil.NoError(t, os.MkdirAll(logDir, 0755))
	transcript := fmt.Sprintf(`{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE"}
{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","model":"gemini-3.8-flash-low","tool_calls":[{"name":"run_command"}]}
{"step_index":2,"type":"GENERIC","source":"MODEL","status":"DONE"}
{"step_index":3,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE"}
{"step_index":4,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","model":"gemini-3.8-flash-medium","tool_calls":[{"name":"read_file"},{"name":"run_command"}]}
{"step_index":5,"type":"GENERIC","source":"MODEL","status":"DONE","content":%q}
{"step_index":7,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","model":"gemini-4-neon-high","tool_calls":[{"name":"run_command"}]}
{"step_index":9`, strings.Repeat("x", 2<<20))
	testutil.NoError(t, os.WriteFile(filepath.Join(logDir, "transcript.jsonl"), []byte(transcript), 0600))
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", conversation)
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", dataDir)

	for _, tc := range []struct {
		name         string
		conversation string
		step         int
		wantModel    string
	}{
		{"second parallel call", conversation, 6, "gemini-3.8-flash-medium"},
		{"different tool at step", conversation, 5, ""},
		{"step outside planner tool calls", conversation, 9, ""},
		{"unmatched conversation", "another-conversation", 6, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ANTIGRAVITY_SOURCE_METADATA", fmt.Sprintf(`{"tool":{"conversationId":%q,"stepIndex":%d,"toolCall":{"id":"call_12345","name":"run_command"}}}`, tc.conversation, tc.step))
			model, err := CurrentModel()
			if model != tc.wantModel || (err != nil) != (tc.wantModel == "") {
				t.Fatalf("CurrentModel() = %q, %v; want %q", model, err, tc.wantModel)
			}
		})
	}
}
