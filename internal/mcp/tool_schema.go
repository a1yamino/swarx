package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

func registerTool[Args, Res any](s *Server, name, description string, handler func(context.Context, Args) (Res, error)) {
	registerToolImpl(s, name, description, false, func(ctx context.Context, _ string, args Args) (any, error) {
		return handler(ctx, args)
	})
}

func registerTaskTool[Args, Res any](s *Server, name, description string, handler func(context.Context, string, Args) (Res, error)) {
	registerToolImpl(s, name, description, true, func(ctx context.Context, taskID string, args Args) (any, error) {
		return handler(ctx, taskID, args)
	})
}

func registerToolImpl[Args any](s *Server, name, description string, withTask bool, handler func(context.Context, string, Args) (any, error)) {
	managedAGY := s.cfg.ManagedSession != nil && s.cfg.ManagedSession.HasAGYContext
	schema, nonblank := toolSchema(reflect.TypeFor[Args](), s.cfg.Mode, withTask, managedAGY)
	tool := Tool{Name: name, Description: description, InputSchema: schema}
	call := func(ctx context.Context, raw json.RawMessage) (any, error) {
		var task leadTaskArgs
		if withTask {
			if err := decodeArgs(raw, &task); err != nil {
				return nil, err
			}
		}
		var args Args
		if err := decodeArgs(raw, &args); err != nil {
			return nil, err
		}
		if withTask {
			taskID, err := s.resolveMCPTaskID(ctx, task.TaskID)
			if err != nil {
				return nil, err
			}
			if taskID == "" {
				return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
			}
			task.TaskID = taskID
		}
		for _, field := range nonblank {
			if strings.TrimSpace(reflect.ValueOf(args).FieldByIndex(field.index).String()) == "" {
				return nil, protocol.Errorf(protocol.ErrInvalidArgument, "%s is required", field.name)
			}
		}
		return handler(ctx, task.TaskID, args)
	}
	s.tools = append(s.tools, registeredTool{Tool: tool, call: call})
}

// The mcp tag describes fields advertised to callers (mcpWorker overrides or
// hides a field when empty in worker mode, and exposes worker-only fields when
// mcp is absent). JSON fields without an active tag can still be decoded for
// aliases, older clients, or explicit permission checks. The required tag lists
// fields in the schema; "nonblank" also validates text before tool-specific rules.
func toolSchema(args reflect.Type, mode Mode, withTask, managed bool) (map[string]any, []textField) {
	properties := map[string]any{}
	var required []string
	var nonblank []textField
	if withTask {
		description := "Task ID."
		if managed {
			description = "Task ID. Omit to use the task for the current hosted Antigravity conversation."
		} else {
			required = append(required, "task_id")
		}
		properties["task_id"] = map[string]any{"type": "string", "description": description}
	}
	for _, field := range reflect.VisibleFields(args) {
		var description string
		var exposed bool
		if mode == ModeWorker {
			if workerDesc, ok := field.Tag.Lookup("mcpWorker"); ok {
				description, exposed = workerDesc, workerDesc != ""
			} else {
				description, exposed = field.Tag.Lookup("mcp")
			}
		} else {
			description, exposed = field.Tag.Lookup("mcp")
		}
		if !exposed {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			panic("MCP schema field requires a JSON name: " + field.Name)
		}
		enum := field.Tag.Get("enum")
		if mode == ModeWorker {
			if workerEnum, ok := field.Tag.Lookup("workerEnum"); ok {
				enum = workerEnum
			}
		}
		property := schemaType(field.Type)
		property["description"] = description
		if enum != "" {
			property["enum"] = strings.Split(enum, ",")
		}
		properties[name] = property
		if rule := field.Tag.Get("required"); rule != "" {
			required = append(required, name)
			if rule == "nonblank" {
				if field.Type.Kind() != reflect.String {
					panic("MCP nonblank field must be text: " + name)
				}
				nonblank = append(nonblank, textField{name, field.Index})
			}
		}
	}
	schema := map[string]any{"type": "object", "properties": properties}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema, nonblank
}

type textField struct {
	name  string
	index []int
}

func schemaType(t reflect.Type) map[string]any {
	switch t.Kind() {
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Int, reflect.Int64:
		return map[string]any{"type": "integer"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Map:
		return map[string]any{"type": "object"}
	case reflect.Slice:
		return map[string]any{"type": "array", "items": schemaType(t.Elem())}
	default:
		panic("unsupported MCP schema type: " + t.String())
	}
}

func decodeArgs(raw json.RawMessage, dst any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return protocol.WrapError(protocol.ErrInvalidArgument, "invalid tool arguments", err)
	}
	return nil
}
