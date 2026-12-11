// Package fakepi provides a Pi RPC transport for tests without starting Pi.
package fakepi

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"slices"
	"sync"

	"github.com/stillpluto/swarx/internal/acp"
)

type Model struct {
	Provider         string         `json:"provider"`
	ID               string         `json:"id"`
	Name             string         `json:"name,omitempty"`
	Reasoning        bool           `json:"reasoning,omitempty"`
	ThinkingLevelMap map[string]any `json:"thinkingLevelMap,omitempty"`
}

type State struct {
	Model        Model  `json:"model"`
	Thinking     string `json:"thinkingLevel"`
	SessionID    string `json:"sessionId"`
	SessionFile  string `json:"sessionFile,omitempty"`
	MessageCount *int   `json:"messageCount,omitempty"`
}

// Config controls one fake Pi connection. A nil OnPrompt completes the turn
// with a short reply. An empty callback ACKs the prompt without settling it.
type Config struct {
	InitialState State
	Models       []Model
	Levels       func(Model) []string

	OverrideProvider, OverrideModelID, ClampThinkingTo string
	OmitBridgeReady, WrongBridgeNonce                  bool
	// When set, stop consuming stdin after this many requests, leaving it open.
	ReadLimit *int
	// IgnoreCommands reads and records these commands without answering them.
	IgnoreCommands   []string
	OmitAbortSettled bool
	OnCommand        func(string)
	OnPrompt         func(Turn)
}

// Turn contains a snapshot of the connection state when Pi accepted a prompt.
type Turn struct {
	State
	Nonce     string
	Send      func(any)
	ReceiveUI func() map[string]any
}

func (t Turn) Complete(text string) {
	t.Send(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role": "assistant", "stopReason": "stop",
			"content": []map[string]any{{"type": "text", "text": text}},
		},
	})
	t.Send(map[string]any{"type": "agent_settled", "aborted": false})
}

// BridgePermission emits a confirm dialog in the same format as the Pi bridge.
func (t Turn) BridgePermission(id, callID, tool, cwd string, input map[string]any) {
	payload, _ := json.Marshal(map[string]any{
		"nonce": t.Nonce, "toolCallId": callID, "toolName": tool, "input": input, "cwd": cwd,
	})
	t.Send(map[string]any{
		"type": "extension_ui_request", "id": id, "method": "confirm", "title": "swarx_pi_perm", "message": string(payload),
	})
}

// Open implements acp.TransportFactory with a pair of unbuffered byte pipes.
func (c Config) Open(_ context.Context, spec acp.SessionSpec) (acp.Transport, error) {
	clientRead, serverWrite := io.Pipe()
	serverRead, clientWrite := io.Pipe()
	p := &pipe{
		output: clientRead, input: clientWrite, serverRead: serverRead, serverWrite: serverWrite,
		closed: make(chan struct{}),
	}
	go c.serve(p, bridgeNonce(spec.Env["SWARX_PI_BRIDGE_CONFIG"]))
	return p, nil
}

func bridgeNonce(path string) string {
	var config struct {
		Nonce string `json:"nonce"`
	}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &config)
	}
	return config.Nonce
}

type pipe struct {
	output      *io.PipeReader
	input       *io.PipeWriter
	serverRead  *io.PipeReader
	serverWrite *io.PipeWriter
	closed      chan struct{}
	closeOnce   sync.Once
}

func (p *pipe) Stdin() io.WriteCloser { return p.input }
func (p *pipe) Stdout() io.ReadCloser { return p.output }
func (p *pipe) Stderr() string        { return "" }
func (p *pipe) Close() error {
	p.closeOnce.Do(func() {
		close(p.closed)
		_ = p.input.Close()
		_ = p.serverWrite.Close()
		_ = p.serverRead.Close()
	})
	return nil
}

func (c Config) serve(p *pipe, nonce string) {
	defer p.serverWrite.Close()
	var writeMu sync.Mutex
	send := func(v any) {
		data, raw := v.([]byte)
		if !raw {
			var err error
			data, err = json.Marshal(v)
			if err != nil {
				return
			}
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_, _ = p.serverWrite.Write(append(data, '\n'))
	}
	if nonce != "" && !c.OmitBridgeReady {
		readyNonce := nonce
		if c.WrongBridgeNonce {
			readyNonce = "wrong-nonce"
		}
		payload, _ := json.Marshal(map[string]any{"kind": "swarx_pi_bridge_ready", "nonce": readyNonce})
		send(map[string]any{
			"type": "extension_ui_request", "id": "ready-1", "method": "notify", "message": string(payload), "notifyType": "info",
		})
	}

	ui := make(chan map[string]any, 16)
	readUI := func() map[string]any {
		select {
		case response := <-ui:
			return response
		case <-p.closed:
			return nil
		}
	}
	state := c.InitialState
	reader := bufio.NewReader(p.serverRead)
	for n := 0; ; n++ {
		if c.ReadLimit != nil && n == *c.ReadLimit {
			<-p.closed
			return
		}
		line, err := reader.ReadBytes('\n')
		if len(line) == 0 && err != nil {
			return
		}
		var req map[string]any
		if json.Unmarshal(line, &req) != nil {
			continue
		}
		command, _ := req["type"].(string)
		if command == "extension_ui_response" {
			select {
			case ui <- req:
			case <-p.closed:
				return
			}
			continue
		}
		if c.OnCommand != nil {
			c.OnCommand(command)
		}
		if slices.Contains(c.IgnoreCommands, command) {
			continue
		}
		reply := func(data any) {
			id, _ := req["id"].(string)
			response := map[string]any{"id": id, "type": "response", "command": command, "success": true}
			if data != nil {
				response["data"] = data
			}
			send(response)
		}
		switch command {
		case "get_state":
			reply(c.reportedState(state))
		case "get_available_models":
			reply(map[string]any{"models": c.Models})
		case "get_available_thinking_levels":
			levels := []string{"off", "minimal", "low", "medium", "high"}
			if c.Levels != nil {
				levels = c.Levels(state.Model)
			}
			reply(map[string]any{"levels": levels})
		case "set_model":
			state.Model.Provider, _ = req["provider"].(string)
			state.Model.ID, _ = req["modelId"].(string)
			reply(map[string]any{"provider": state.Model.Provider, "id": state.Model.ID})
		case "set_thinking_level":
			state.Thinking, _ = req["level"].(string)
			reply(nil)
		case "prompt":
			reply(map[string]any{"disposition": "started"})
			turn := Turn{State: state, Nonce: nonce, Send: send, ReceiveUI: readUI}
			if c.OnPrompt != nil {
				go c.OnPrompt(turn)
			} else {
				const greeting = "hello from pi"
				send(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "delta": greeting}})
				turn.Complete(greeting)
			}
		case "abort":
			reply(nil)
			if !c.OmitAbortSettled {
				send(map[string]any{"type": "agent_settled", "aborted": true})
			}
		}
	}
}

func (c Config) reportedState(s State) State {
	if c.OverrideProvider != "" {
		s.Model.Provider = c.OverrideProvider
	}
	if c.OverrideModelID != "" {
		s.Model.ID = c.OverrideModelID
	}
	if s.Model.Name != "" {
		s.Model.Name = s.Model.Provider + "/" + s.Model.ID
	}
	if c.ClampThinkingTo != "" {
		s.Thinking = c.ClampThinkingTo
	}
	return s
}
