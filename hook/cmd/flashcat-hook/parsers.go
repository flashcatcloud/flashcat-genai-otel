package main

import (
	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/antigravity"
	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/claude"
	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/codebuddy"
	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/codex"
	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/cursor"
	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/deepseek"
	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/model"
	"github.com/flashcatcloud/flashcat-genai-otel/hook/internal/opencode"
)

// parsers maps the CLI tool name to its parser constructor.
var parsers = map[string]func() model.Parser{
	"claude":    claude.New,
	"codex":     codex.New,
	"cursor":    cursor.New,
	"agy":       antigravity.New,
	"dsh":       deepseek.New,
	"opencode":  opencode.New,
	"codebuddy": codebuddy.New,
}
