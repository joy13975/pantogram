package main

import (
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Requesty includes stream bookkeeping and fields from other block types.
// Claude Code saves them verbatim, and Anthropic rejects them on replay.
func normalizeClaudeBlocks(data []byte, value gjson.Result) []byte {
	var out []byte
	start := 0
	clean := func(_, block gjson.Result) bool {
		var extra []string
		switch block.Get("type").String() {
		case "tool_use", "server_tool_use", "mcp_tool_use", "redacted_thinking":
			extra = []string{"index", "text", "thinking", "citations"}
		case "thinking":
			extra = []string{"index", "text", "citations"}
		case "text":
			extra = []string{"index", "thinking"}
		default:
			return true
		}

		raw := block.Raw
		for _, field := range extra {
			if block.Get(field).Exists() {
				var err error
				raw, err = sjson.Delete(raw, field)
				if err != nil {
					panic(err)
				}
			}
		}
		if len(raw) != len(block.Raw) {
			out = append(out, data[start:block.Index]...)
			out = append(out, raw...)
			start = block.Index + len(block.Raw)
		}
		return true
	}
	if value.IsArray() {
		value.ForEach(func(_, message gjson.Result) bool {
			if message.Get("role").String() == "assistant" {
				message.Get("content").ForEach(clean)
			}
			return true
		})
	} else {
		switch value.Get("type").String() {
		case "content_block_start":
			clean(gjson.Result{}, value.Get("content_block"))
		case "message_start":
			value.Get("message.content").ForEach(clean)
		case "message":
			value.Get("content").ForEach(clean)
		}
	}
	if start == 0 {
		return data
	}
	return append(out, data[start:]...)
}
