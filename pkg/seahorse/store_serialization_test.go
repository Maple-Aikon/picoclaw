package seahorse

import (
	"strings"
	"testing"
)

// TestStoreSerialization_NeutralNarrativeAntiPriming verifies that
// partsToReadableContent generates neutral narrative text rather than
// bracketed [tool_use: ...] syntax that primes the LLM to emit raw pseudo-syntax.
func TestStoreSerialization_NeutralNarrativeAntiPriming(t *testing.T) {
	parts := []MessagePart{
		{Type: "text", Text: "I will inspect the workspace"},
		{Type: "tool_use", Name: "read_file", Arguments: `{"path":"config.json"}`, ToolCallID: "call_abc123"},
		{Type: "tool_result", Text: `{"status":"ok"}`, ToolCallID: "call_abc123"},
		{Type: "media", MediaURI: "/tmp/photo.jpg", MimeType: "image/jpeg"},
	}

	readable := partsToReadableContent(parts)

	// Verify no priming syntax exists
	if strings.Contains(readable, "[tool_use:") {
		t.Errorf("readable content contains priming string '[tool_use:':\n%s", readable)
	}
	if strings.Contains(readable, "[tool_result for") {
		t.Errorf("readable content contains priming string '[tool_result for':\n%s", readable)
	}

	// Verify neutral narrative representations exist
	if !strings.Contains(readable, "⚙️ Action: called tool \"read_file\"") {
		t.Errorf("missing neutral action header:\n%s", readable)
	}
	if !strings.Contains(readable, "↳ Result: {\"status\":\"ok\"}") {
		t.Errorf("missing neutral result header:\n%s", readable)
	}
	if !strings.Contains(readable, "📎 Media: /tmp/photo.jpg (image/jpeg)") {
		t.Errorf("missing neutral media header:\n%s", readable)
	}
}

// TestStoreSerialization_ContentOmitsRawArguments verifies the PR1 change on
// the stored text.
//
// The raw tool arguments are no longer part of messages.content. They travel
// to the provider through the structured tool_calls channel and are indexed
// separately by message_parts_fts, so putting them here as well would send
// every argument to the model twice.
func TestStoreSerialization_ContentOmitsRawArguments(t *testing.T) {
	parts := []MessagePart{
		{Type: "text", Text: "I will inspect the workspace"},
		{Type: "tool_use", Name: "read_file", Arguments: `{"path":"config.json"}`, ToolCallID: "call_abc123"},
		{Type: "tool_result", Text: `{"status":"ok"}`, ToolCallID: "call_abc123"},
	}

	readable := partsToReadableContent(parts)

	if strings.Contains(readable, `"path":"config.json"`) {
		t.Errorf("readable content still carries the raw tool arguments: %s", readable)
	}
	if !strings.Contains(readable, "⚙️ Action: called tool \"read_file\"") {
		t.Errorf("missing neutral action header: %s", readable)
	}
}

// TestStoreSerialization_IntentLineIsRendered verifies that the grounding
// rationale survives the render even though the arguments do not.
//
// The `intent` field is the whole point of PR1: the model can still read WHY
// it called the tool, without re-sending the payload.
func TestStoreSerialization_IntentLineIsRendered(t *testing.T) {
	parts := []MessagePart{
		{Type: "text", Text: "I will inspect the workspace"},
		{
			Type:       "tool_use",
			Name:       "read_file",
			Arguments:  `{"path":"config.json","intent":"read the project config"}`,
			ToolCallID: "call_abc123",
		},
	}

	readable := partsToReadableContent(parts)

	if !strings.Contains(readable, "Intent: read the project config") {
		t.Errorf("missing the Intent line: %s", readable)
	}
	if strings.Contains(readable, `"path":"config.json"`) {
		t.Errorf("readable content still carries the raw tool arguments: %s", readable)
	}
	if !strings.Contains(readable, "⚙️ Action: called tool \"read_file\"") {
		t.Errorf("missing neutral action header: %s", readable)
	}
}

// TestStoreSerialization_SummarySourceKeepsArguments verifies the OTHER half
// of the split.
//
// The summarizer is a text model with no structured tool_calls channel, so
// the summary source MUST carry the arguments — otherwise every leaf summary
// loses exactly the technical detail it exists to preserve.
func TestStoreSerialization_SummarySourceKeepsArguments(t *testing.T) {
	parts := []MessagePart{
		{Type: "text", Text: "I will inspect the workspace"},
		{Type: "tool_use", Name: "read_file", Arguments: `{"path":"config.json"}`, ToolCallID: "call_abc123"},
	}

	summarySource := partsToSummarySource(parts)

	if !strings.Contains(summarySource, `"path":"config.json"`) {
		t.Errorf("summary source lost the tool arguments: %s", summarySource)
	}
	if !strings.Contains(summarySource, "I will inspect the workspace") {
		t.Errorf("summary source lost the narrative: %s", summarySource)
	}
}
