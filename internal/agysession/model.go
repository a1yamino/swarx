// Package agysession reads model metadata for the Antigravity tool invocation
// that launched the calling process.
package agysession

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const transcriptReadSize = 32 << 10

type toolSource struct {
	ConversationID string `json:"conversationId"`
	StepIndex      int    `json:"stepIndex"`
	ToolCall       struct {
		Name string `json:"name"`
	} `json:"toolCall"`
}

func parseToolSource(raw string) (toolSource, error) {
	var source struct {
		Tool toolSource `json:"tool"`
	}
	err := json.Unmarshal([]byte(raw), &source)
	return source.Tool, err
}

func validConversationID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, "/\\\r\n")
}

// CurrentConversationID identifies the foreground AGY conversation from the tool
// invocation. If the host provides both identifiers they must agree.
func CurrentConversationID() string {
	id := strings.TrimSpace(os.Getenv("ANTIGRAVITY_CONVERSATION_ID"))
	if raw := os.Getenv("ANTIGRAVITY_SOURCE_METADATA"); raw != "" {
		tool, err := parseToolSource(raw)
		if err != nil || tool.ConversationID == "" || (id != "" && tool.ConversationID != id) {
			return ""
		}
		id = tool.ConversationID
	}
	if !validConversationID(id) {
		return ""
	}
	return id
}

type transcriptRecord struct {
	StepIndex *int   `json:"step_index"`
	Type      string `json:"type"`
	Source    string `json:"source"`
	Status    string `json:"status"`
	Model     string `json:"model"`
	ToolCalls []struct {
		Name string `json:"name"`
	} `json:"tool_calls"`
}

// CurrentModel returns the model that generated the calling Antigravity tool
// invocation, including the effort suffix when Antigravity records one.
func CurrentModel() (string, error) {
	model, err := readCurrentModel(os.Getenv("ANTIGRAVITY_APP_DATA_DIR"), os.Getenv("ANTIGRAVITY_CONVERSATION_ID"), os.Getenv("ANTIGRAVITY_SOURCE_METADATA"))
	if err != nil {
		return "", fmt.Errorf("read active Antigravity turn model (or supply its exact model ID via --foreground-model): %w", err)
	}
	return model, nil
}

func readCurrentModel(dataDir, conversationID, sourceMetadata string) (string, error) {
	if dataDir == "" || conversationID == "" || sourceMetadata == "" {
		return "", errors.New("the calling process is missing Antigravity tool metadata")
	}
	if !validConversationID(conversationID) {
		return "", errors.New("invalid Antigravity conversation ID")
	}
	tool, err := parseToolSource(sourceMetadata)
	if err != nil || tool.ConversationID != conversationID || tool.StepIndex <= 0 || tool.ToolCall.Name == "" {
		return "", errors.New("Antigravity metadata does not identify a tool step in the current conversation")
	}

	path := filepath.Join(dataDir, "brain", conversationID, ".system_generated", "logs", "transcript.jsonl")
	transcript, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open current Antigravity transcript: %w", err)
	}
	defer transcript.Close()

	info, err := transcript.Stat()
	if err != nil {
		return "", fmt.Errorf("stat current Antigravity transcript: %w", err)
	}
	reader := reverseTranscript{file: transcript, offset: info.Size()}
	return modelForTool(&reader, tool)
}

// reverseTranscript reads from a snapshot of the end, keeping only the
// current window and any line that extends across its beginning.
type reverseTranscript struct {
	file   *os.File
	offset int64
	tail   []byte
}

func (r *reverseTranscript) previousLine() ([]byte, error) {
	for {
		if newline := bytes.LastIndexByte(r.tail, '\n'); newline >= 0 {
			line := r.tail[newline+1:]
			r.tail = r.tail[:newline]
			return line, nil
		}
		if r.offset == 0 {
			if len(r.tail) == 0 {
				return nil, io.EOF
			}
			line := r.tail
			r.tail = nil
			return line, nil
		}
		// Grow geometrically only while assembling one oversized record.
		readSize := min(max(transcriptReadSize, int64(len(r.tail))), r.offset)
		r.offset -= readSize
		window := make([]byte, readSize+int64(len(r.tail)))
		if _, err := r.file.ReadAt(window[:readSize], r.offset); err != nil {
			return nil, fmt.Errorf("read current Antigravity transcript: %w", err)
		}
		copy(window[readSize:], r.tail)
		r.tail = window
	}
}

func modelForTool(reader *reverseTranscript, tool toolSource) (string, error) {
	// Ignore a trailing fragment that Antigravity may still be writing.
	if _, err := reader.previousLine(); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	for {
		line, err := reader.previousLine()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var record transcriptRecord
		if err := json.Unmarshal(line, &record); err != nil {
			return "", errors.New("invalid Antigravity transcript record")
		}
		if record.StepIndex == nil || *record.StepIndex >= tool.StepIndex {
			continue
		}
		if record.Type == "USER_INPUT" {
			break
		}
		if record.Type != "PLANNER_RESPONSE" {
			continue
		}
		// agy assigns consecutive step indexes to the planner's tool calls
		// in order, including calls executed in parallel.
		index := tool.StepIndex - *record.StepIndex - 1
		if *record.StepIndex < 0 || index < 0 || index >= len(record.ToolCalls) || record.ToolCalls[index].Name != tool.ToolCall.Name {
			break
		}
		if model := strings.TrimSpace(record.Model); record.Source == "MODEL" && record.Status == "DONE" && model != "" {
			return model, nil
		}
		break
	}
	return "", errors.New("the current Antigravity tool step has no matching completed model response in the transcript")
}
