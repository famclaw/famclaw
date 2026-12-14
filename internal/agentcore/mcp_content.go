package agentcore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/famclaw/famclaw/internal/diag"
	"github.com/famclaw/famclaw/internal/llm"
)

// mcpEmptyResultNote is the honest tool-role message for a call that
// completed successfully but returned no content at all. It tells the model
// the truth without inventing a result, and it is deliberately NOT recorded
// as tool evidence: an empty result must not clear the outbound provenance
// gate.
const mcpEmptyResultNote = "Tool completed successfully but returned no content."

// StructuredEvidenceText renders a tool result's structured content as text
// evidence. An MCP tool may return its answer solely as structuredContent;
// reading only Content would hand the model an empty tool message and discard
// the result before answer generation. Prefers the original wire bytes
// (RawStructuredContent) so numeric fidelity is preserved, falling back to
// marshaling the decoded value. Returns "" when the result carries no
// structured content or the content is structurally empty (null, {}, [], or
// ""): an empty container holds no result and must not clear the outbound
// provenance gate, so callers can distinguish "no evidence" from evidence.
func StructuredEvidenceText(result *mcpgo.CallToolResult) string {
	if result == nil {
		return ""
	}
	if trimmed := bytes.TrimSpace(result.RawStructuredContent); len(trimmed) > 0 && !jsonStructurallyEmpty(trimmed) {
		return string(trimmed)
	}
	if result.StructuredContent != nil {
		if b, err := json.Marshal(result.StructuredContent); err == nil && !jsonStructurallyEmpty(b) {
			return string(b)
		}
	}
	return ""
}

// jsonStructurallyEmpty reports whether compact JSON bytes are a structural
// empty: null, {}, [], or "". Bytes that are not valid JSON are an opaque
// value, not an empty one.
func jsonStructurallyEmpty(b []byte) bool {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return false
	}
	switch t := v.(type) {
	case nil:
		return true
	case map[string]any:
		return len(t) == 0
	case []any:
		return len(t) == 0
	case string:
		return strings.TrimSpace(t) == ""
	}
	return false
}

// SplitMCPContent splits an MCP tool result's content blocks into joined
// text and base64 image payloads (returned as data: URIs). Embedded text
// resources contribute their text; blocks whose payload is not renderable
// text (audio, binary resources) are skipped here — callers surface them
// via UnrenderableContentNote instead of silently dropping them. Before
// this, the tool loop JSON-stringified result.Content wholesale, so an
// image block arrived in the transcript as a raw base64 blob — invisible to
// the vision path, context-window-destroying, and copied into every audit
// copy of the transcript. Exported because the subagent executor applies
// the same text-vs-image evidence rule to its MCP dispatch path.
func SplitMCPContent(content []mcpgo.Content) (text string, images []string) {
	var texts []string
	for _, c := range content {
		switch block := c.(type) {
		case mcpgo.TextContent:
			texts = append(texts, block.Text)
		case *mcpgo.TextContent:
			texts = append(texts, block.Text)
		case mcpgo.ImageContent:
			images = append(images, imageDataURI(block.MIMEType, block.Data))
		case *mcpgo.ImageContent:
			images = append(images, imageDataURI(block.MIMEType, block.Data))
		case mcpgo.EmbeddedResource:
			if t := embeddedResourceText(block); t != "" {
				texts = append(texts, t)
			}
		case *mcpgo.EmbeddedResource:
			if block != nil {
				if t := embeddedResourceText(*block); t != "" {
					texts = append(texts, t)
				}
			}
		}
	}
	return strings.Join(texts, "\n"), images
}

// embeddedResourceText returns the text carried by an embedded resource, or
// "" for binary (blob) payloads and unknown content shapes.
func embeddedResourceText(r mcpgo.EmbeddedResource) string {
	switch rc := r.Resource.(type) {
	case mcpgo.TextResourceContents:
		return rc.Text
	case *mcpgo.TextResourceContents:
		if rc != nil {
			return rc.Text
		}
	}
	return ""
}

// UnrenderableContentNote builds an honest display note for content blocks
// that carry a payload this context cannot render — audio, binary embedded
// resources, or block types this build does not know. Before this, such
// blocks collapsed to the bare "OK" placeholder, silently discarding the
// tool's payload. The note names the tool and the unrenderable block kinds
// without ever embedding base64; it is scaffolding, not tool output, so
// callers must not record it as evidence. Returns "" when every block is
// empty text or a kind SplitMCPContent already renders.
func UnrenderableContentNote(toolName string, content []mcpgo.Content) string {
	kinds := make([]string, 0, len(content))
	for _, c := range content {
		if k := contentBlockKind(c); k != "" {
			kinds = append(kinds, k)
		}
	}
	if len(kinds) == 0 {
		return ""
	}
	return fmt.Sprintf("[%s returned %d content block(s) with no renderable text in this context: %s]", toolName, len(kinds), strings.Join(kinds, ", "))
}

// contentBlockKind names a content block whose payload has no renderable
// text form, or "" when the block carries renderable text (or is empty).
// Images return "" because the dispatch paths note them separately.
func contentBlockKind(c mcpgo.Content) string {
	switch block := c.(type) {
	case mcpgo.TextContent:
		if strings.TrimSpace(block.Text) != "" {
			return ""
		}
	case *mcpgo.TextContent:
		if block != nil && strings.TrimSpace(block.Text) != "" {
			return ""
		}
	case mcpgo.ImageContent, *mcpgo.ImageContent:
		return ""
	case mcpgo.AudioContent, *mcpgo.AudioContent:
		return "audio"
	case mcpgo.EmbeddedResource:
		if embeddedResourceText(block) != "" {
			return ""
		}
		return "resource"
	case *mcpgo.EmbeddedResource:
		if block != nil && embeddedResourceText(*block) != "" {
			return ""
		}
		return "resource"
	default:
		return "unsupported"
	}
	return ""
}

// imageDataURI formats base64 payload + mime as an OpenAI-style image_url
// data URI. Falls back to image/png when the server omitted the mime type.
func imageDataURI(mimeType, base64Data string) string {
	if mimeType == "" {
		mimeType = "image/png"
	}
	return "data:" + mimeType + ";base64," + base64Data
}

// imagesToContentParts wraps data URIs as OpenAI-style image_url content
// parts for the describe request.
func imagesToContentParts(images []string) []any {
	parts := make([]any, 0, len(images))
	for _, uri := range images {
		parts = append(parts, map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": uri},
		})
	}
	return parts
}

// describeBatchImages runs the no-tools vision describe step over the
// images a batch of MCP tool results produced, reusing the same
// describeImageIfPresent mechanism as stage_llm_call (local multimodal
// models silently drop tool calls when an image and tools share a
// request, so the description is produced separately and only its text
// continues). A describe failure must not deny the user a reply: the
// image is dropped and an honest note is returned instead. The bool
// reports whether the note is an actual description that reached the
// model; on failure or empty description it is false, so the caller
// knows no textual result emerged from the image and image-only tool
// results must not count as provenance evidence.
func describeBatchImages(ctx context.Context, client llm.Chatter, temperature float64, images []string) (string, bool) {
	descMsgs := []llm.Message{{
		Role:         "user",
		Content:      "describe",
		ContentParts: imagesToContentParts(images),
	}}
	desc, err := describeImageIfPresent(ctx, client, descMsgs, temperature, 0)
	if err != nil {
		// The error text is redacted for the process log, and the model-
		// facing note is FIXED: the error (e.g. a provider status error)
		// must never be interpolated into the next model request, which
		// could carry provider-echoed credentials or private content.
		log.Printf("[agentcore][tool_loop] screenshot describe failed: %s - dropping image", diag.RedactError(err))
		return "[vision] describe step failed; screenshot dropped, not shown to you.", false
	}
	if strings.TrimSpace(desc) == "" {
		return "[vision] describe step returned no description; screenshot dropped, not shown to you.", false
	}
	return "[vision description of tool screenshot(s)]: " + desc, true
}
