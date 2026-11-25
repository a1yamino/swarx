// Package codexsession reads model metadata from the local Codex thread that
// launched the current process.
package codexsession

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// CurrentModel returns the model recorded in the calling Codex thread's active
// turn. Codex does not persist transient provider-side model reroutes here.
func CurrentModel() (string, error) {
	threadID := os.Getenv("CODEX_THREAD_ID")
	if threadID == "" {
		return "", errors.New("CODEX_THREAD_ID is missing; run from the active Codex turn or supply its exact model ID via --foreground-model")
	}

	sqliteHome := os.Getenv("CODEX_SQLITE_HOME")
	if sqliteHome == "" {
		sqliteHome = os.Getenv("CODEX_HOME")
	}
	if sqliteHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("locate Codex home: %w", err)
		}
		sqliteHome = filepath.Join(home, ".codex")
	}

	model, err := currentModel(sqliteHome, threadID)
	if err != nil {
		return "", fmt.Errorf("read active Codex turn model (or supply its exact model ID via --foreground-model): %w", err)
	}
	return model, nil
}

func currentModel(sqliteHome, threadID string) (string, error) {
	var rolloutPath string
	err := readIndex(sqliteHome, "state_5.sqlite", `SELECT rollout_path FROM threads WHERE id = ?`, threadID, &rolloutPath)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errors.New("the current thread is missing from the local Codex index")
	}
	if err != nil {
		return "", err
	}
	rollout, err := os.Open(rolloutPath)
	if err != nil {
		return "", fmt.Errorf("open indexed Codex rollout: %w", err)
	}
	defer rollout.Close()

	reader := bufio.NewReader(rollout)
	metadata, err := readRecord(reader)
	if err != nil || metadata.Type != "session_meta" || metadata.Payload.ID != threadID {
		return "", errors.New("Codex rollout does not identify the current thread")
	}

	var turnID string
	switch metadata.Payload.HistoryMode {
	case "paginated":
		var status string
		var offset sql.NullInt64
		err := readIndex(sqliteHome, "thread_history_1.sqlite", `SELECT turn_id, status, rollout_byte_offset
			FROM thread_turns WHERE thread_id = ? ORDER BY rollout_ordinal DESC LIMIT 1`, threadID, &turnID, &status, &offset)
		if errors.Is(err, sql.ErrNoRows) {
			return "", errors.New("the current thread has no indexed turn")
		}
		if err != nil {
			return "", err
		}
		if status != "inProgress" || !offset.Valid || offset.Int64 <= 0 || turnID == "" {
			return "", errors.New("the current thread has no indexed active turn")
		}
		if _, err := rollout.Seek(offset.Int64, io.SeekStart); err != nil {
			return "", fmt.Errorf("seek to active Codex turn: %w", err)
		}
		reader.Reset(rollout)
	case "", "legacy":
		// Older Codex releases only store turn boundaries in the rollout.
	default:
		return "", errors.New("unsupported Codex rollout history mode")
	}
	return activeModel(reader, turnID)
}

// HasThread reports whether the Codex home indexes the given native session.
// An uninitialized home has no indexed threads.
func HasThread(sqliteHome, threadID string) (bool, error) {
	const indexName = "state_5.sqlite"
	if _, err := os.Stat(filepath.Join(sqliteHome, indexName)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	var id string
	err := readIndex(sqliteHome, indexName, `SELECT id FROM threads WHERE id = ?`, threadID, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func readIndex(home, name, query, threadID string, dest ...any) error {
	path, err := filepath.Abs(filepath.Join(home, name))
	if err != nil {
		return err
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return fmt.Errorf("open Codex index %s: %w", name, err)
	}
	defer db.Close()
	if err := db.QueryRow(query, threadID).Scan(dest...); err != nil {
		return fmt.Errorf("read Codex index %s: %w", name, err)
	}
	return nil
}

type rolloutRecord struct {
	Type    string `json:"type"`
	Payload struct {
		Type        string `json:"type"`
		ID          string `json:"id"`
		HistoryMode string `json:"history_mode"`
		TurnID      string `json:"turn_id"`
		Model       string `json:"model"`
	} `json:"payload"`
}

func readRecord(reader *bufio.Reader) (rolloutRecord, error) {
	var record rolloutRecord
	line, err := reader.ReadBytes('\n')
	if err != nil {
		// A concurrent append may leave a partial final record until the flush.
		return record, err
	}
	var header struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(line, &header); err != nil {
		return record, errors.New("invalid Codex rollout record")
	}
	switch header.Type {
	case "session_meta", "event_msg", "turn_context":
		if err := json.Unmarshal(line, &record); err != nil {
			return record, errors.New("invalid Codex rollout metadata")
		}
	}
	return record, nil
}

func activeModel(reader *bufio.Reader, indexedTurn string) (string, error) {
	var turnID, model string
	for {
		record, err := readRecord(reader)
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		payload := record.Payload
		switch record.Type {
		case "event_msg":
			switch payload.Type {
			case "task_started", "turn_started":
				if indexedTurn != "" && payload.TurnID != indexedTurn {
					return "", errors.New("the indexed Codex turn is no longer active")
				}
				turnID, model = payload.TurnID, ""
			case "task_complete", "turn_complete", "turn_aborted":
				if payload.TurnID == "" || payload.TurnID == turnID {
					turnID, model = "", ""
				}
			}
		case "turn_context":
			if turnID != "" && payload.TurnID == turnID {
				model = strings.TrimSpace(payload.Model)
			}
		}
	}
	if model == "" {
		return "", errors.New("Codex has no recorded model for the active turn")
	}
	return model, nil
}
