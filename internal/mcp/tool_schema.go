package mcp

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

func registerTool[Args any](s *Server, name, description string, handler func(context.Context, Args) (any, error)) {
	schema, nonblank := toolSchema(reflect.TypeFor[Args](), s.cfg.Mode)
	tool := Tool{Name: name, Description: description, InputSchema: schema}
	call := func(ctx context.Context, raw json.RawMessage) (any, error) {
		var args Args
		if err := decodeArgs(raw, &args); err != nil {
			return nil, err
		}
		if taskArgs, ok := any(&args).(interface{ resolveTask() error }); ok {
			if err := taskArgs.resolveTask(); err != nil {
				return nil, err
			}
		}
		for _, field := range nonblank {
			if strings.TrimSpace(reflect.ValueOf(args).FieldByIndex(field.index).String()) == "" {
				return nil, protocol.Errorf(protocol.ErrInvalidArgument, "%s is required", field.name)
			}
		}
		return handler(ctx, args)
	}
	s.tools = append(s.tools, registeredTool{Tool: tool, call: call})
}

// The mcp tag describes fields advertised to callers. JSON fields without a tag
// can still be decoded for aliases, older clients, or explicit permission checks.
// The required tag lists fields in the schema. A value of "nonblank" also
// validates text after task resolution, before tool-specific rules run.
func toolSchema(args reflect.Type, mode Mode) (map[string]any, []textField) {
	properties := map[string]any{}
	var required []string
	var nonblank []textField
	for _, field := range reflect.VisibleFields(args) {
		description, exposed := field.Tag.Lookup("mcp")
		if !exposed {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			panic("MCP schema field requires a JSON name: " + field.Name)
		}
		enum := field.Tag.Get("enum")
		if mode == ModeWorker {
			if workerDescription, ok := field.Tag.Lookup("mcpWorker"); ok {
				description = workerDescription
			}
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
