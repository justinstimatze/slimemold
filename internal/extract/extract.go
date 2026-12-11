package extract

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/justinstimatze/slimemold/internal/toolforce"
	"github.com/justinstimatze/slimemold/types"
)

// Extractor calls the Anthropic API to extract claims from transcripts.
type Extractor struct {
	client        *anthropic.Client
	model         string
	KnowledgeMode bool // when true, shifts extraction toward knowledge gaps
	DocumentMode  bool // when true, treats input as authored prose, not conversation
}

// New creates a new Extractor.
func New(apiKey, model string) *Extractor {
	client := anthropic.NewClient(option.WithAPIKey(apiKey))
	return &Extractor{
		client: &client,
		model:  model,
	}
}

// Model returns the extraction model name (used as part of cache keys).
func (e *Extractor) Model() string {
	return e.model
}

// ExtractFromTranscript reads a transcript file and extracts claims.
// existingClaims provides context for cross-batch edge resolution.
func (e *Extractor) ExtractFromTranscript(ctx context.Context, transcriptPath string, sinceTurn int, existingClaims []ExistingClaimRef) (*types.ExtractionResult, error) {
	chunk, _, err := ReadTranscriptChunk(transcriptPath, sinceTurn)
	if err != nil {
		return nil, fmt.Errorf("reading transcript: %w", err)
	}
	if strings.TrimSpace(chunk) == "" {
		return &types.ExtractionResult{}, nil
	}

	return e.Extract(ctx, chunk, existingClaims)
}

// ReadTranscriptChunk reads the recent slice of a transcript (role-prefixed,
// 50-message cap, last-2MB tail seek for baseline reads). Exported so callers
// that need the same chunk for downstream work (e.g. n-gram context selection
// or basis validation) can read once and share — historically CoreParseTranscript
// called readRecentTranscript indirectly via the extractor AND readTranscriptText
// directly, doing two full-file scans per fire on multi-MB transcripts.
//
// readThroughTurn reports the raw turn number the scan actually reached —
// the caller MUST use this (not a full-file turn count) to advance an
// incremental (sinceTurn > 0) cursor. When a backlog exceeds the 50-message
// cap, the scan stops well short of the transcript's end; advancing the
// cursor to the current total instead silently discards every turn between
// the cap and the end, once per fire, forever — the graph looks like it's
// keeping up while it's actually dropping data. See
// FEEDBACK-extraction-backlog-ratchet.md. readThroughTurn is 0 for baseline
// reads (sinceTurn == 0) — that path intentionally seeks to the tail rather
// than scanning from turn 1, so it has no meaningful boundary to report; the
// caller should fall back to a full-file count there, as before.
func ReadTranscriptChunk(transcriptPath string, sinceTurn int) (chunk string, readThroughTurn int, err error) {
	return readRecentTranscript(transcriptPath, sinceTurn)
}

// ReadTranscriptChunkFrom is ReadTranscriptChunk resuming from a saved cursor (used only when it matches the path
// and sinceTurn exactly), and returning the cursor at readThroughTurn to save for the next fire.
func ReadTranscriptChunkFrom(transcriptPath string, sinceTurn int, from Cursor) (chunk string, readThroughTurn int, end Cursor, err error) {
	return readRecentTranscriptFrom(transcriptPath, sinceTurn, from)
}

// Extract sends a text chunk to the LLM and returns extracted claims.
func (e *Extractor) Extract(ctx context.Context, text string, existingClaims []ExistingClaimRef) (*types.ExtractionResult, error) {
	existingContext := formatExistingClaims(existingClaims)
	userPrompt := fmt.Sprintf(userPromptTemplate, text, existingContext)

	schema := buildExtractionSchema()

	sysPrompt := systemPrompt
	if e.KnowledgeMode {
		sysPrompt += knowledgeModeSupplement
	}
	if e.DocumentMode {
		sysPrompt += documentModeSupplement
	}

	// Add a timeout to prevent indefinite hangs on API issues
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	params := anthropic.MessageNewParams{
		Model:     e.model,
		MaxTokens: 16384,
		// Claude Sonnet 5 defaults to adaptive thinking ON when Thinking is
		// omitted (Sonnet 4.6 ran thinking-off by omission) — explicitly
		// disabled here to preserve that behavior. Thinking tokens would
		// otherwise eat into this fixed 16384-token budget shared with the
		// structured extraction output, raising truncation risk on exactly
		// the failure path FEEDBACK-extraction-backlog-ratchet.md covers,
		// and adds cost this hook already fires often enough to be
		// deliberate about (see CLAUDE.md's extraction-cost section).
		Thinking: anthropic.ThinkingConfigParamUnion{OfDisabled: &anthropic.ThinkingConfigDisabledParam{}},
		System: []anthropic.TextBlockParam{
			{
				Text:         sysPrompt,
				CacheControl: anthropic.CacheControlEphemeralParam{Type: "ephemeral", TTL: anthropic.CacheControlEphemeralTTLTTL1h},
			},
		},
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(userPrompt)),
		},
		Tools: []anthropic.ToolUnionParam{
			{
				OfTool: &anthropic.ToolParam{
					Name:         "extract_claims",
					Description:  anthropic.String("Output the extracted claims as structured data"),
					InputSchema:  schema,
					CacheControl: anthropic.CacheControlEphemeralParam{Type: "ephemeral", TTL: anthropic.CacheControlEphemeralTTLTTL1h},
				},
			},
		},
	}
	// Sonnet/Opus/Fable 5.5 return a 400 on a forced tool_choice.
	toolforce.Force(&params, "extract_claims")
	resp, err := e.client.Messages.New(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("anthropic API call: %w", err)
	}

	// Check for truncation — if output was cut off, the JSON is invalid
	if resp.StopReason == "refusal" {
		return nil, fmt.Errorf("extraction refused by the model")
	}
	if resp.StopReason == "max_tokens" {
		return nil, fmt.Errorf("extraction truncated (max_tokens) — input may be too large for output budget")
	}

	// Find the tool_use block
	for _, block := range resp.Content {
		if block.Type == "tool_use" {
			var result types.ExtractionResult
			raw, err := json.Marshal(block.Input)
			if err != nil {
				return nil, fmt.Errorf("marshaling tool input: %w", err)
			}
			if err := decodeExtraction(raw, &result); err != nil {
				return nil, fmt.Errorf("parsing extraction result: %w", err)
			}
			return &result, nil
		}
	}

	return nil, fmt.Errorf("no tool_use block in response")
}

// decodeExtraction unmarshals the tool input, accepting a `claims` field that
// the model sent as a JSON-encoded string. Forced tool_choice constrains the
// tool name, not the argument encoding: claude-sonnet-5 returns the whole
// input re-wrapped as a string, {"claims":"{\"claims\":[...]}"}, and a bare
// stringified array is the other shape seen in the wild. Both are unwrapped;
// anything else returns the original decode error.
func decodeExtraction(raw []byte, result *types.ExtractionResult) error {
	return decodeExtractionDepth(raw, result, 2)
}

func decodeExtractionDepth(raw []byte, result *types.ExtractionResult, depth int) error {
	err := json.Unmarshal(raw, result)
	if err == nil || depth == 0 {
		return err
	}
	var fields map[string]json.RawMessage
	var encoded string
	if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(fields["claims"], &encoded) != nil {
		return err
	}
	*result = types.ExtractionResult{}
	if json.Unmarshal([]byte(encoded), &result.Claims) == nil {
		return nil
	}
	*result = types.ExtractionResult{}
	if decodeExtractionDepth([]byte(encoded), result, depth-1) == nil {
		return nil
	}
	return err
}

func buildExtractionSchema() anthropic.ToolInputSchemaParam {
	return anthropic.ToolInputSchemaParam{
		Type: "object",
		Properties: map[string]interface{}{
			"claims": map[string]interface{}{
				"type": "array",
				"items": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"index":      map[string]interface{}{"type": "integer", "description": "Sequential index starting from 0, unique within this batch"},
						"text":       map[string]string{"type": "string", "description": "The claim, stated concisely"},
						"basis":      map[string]interface{}{"type": "string", "enum": []string{"research", "empirical", "analogy", "vibes", "llm_output", "deduction", "assumption", "definition", "convention"}},
						"source":     map[string]string{"type": "string", "description": "Citation if available"},
						"confidence": map[string]interface{}{"type": "number", "minimum": 0, "maximum": 1},
						"speaker":    map[string]interface{}{"type": "string", "enum": []string{"user", "assistant", "document"}},
						// Intra-batch edges (numeric indices within this extraction)
						"depends_on_indices":  map[string]interface{}{"type": "array", "items": map[string]string{"type": "integer"}, "description": "Indices of claims in THIS batch that this claim depends on"},
						"supports_indices":    map[string]interface{}{"type": "array", "items": map[string]string{"type": "integer"}, "description": "Indices of claims in THIS batch that this claim supports"},
						"contradicts_indices": map[string]interface{}{"type": "array", "items": map[string]string{"type": "integer"}, "description": "Indices of claims in THIS batch that this claim contradicts"},
						"questions_indices":   map[string]interface{}{"type": "array", "items": map[string]string{"type": "integer"}, "description": "Indices of claims in THIS batch that this claim raises doubt about (epistemic challenge without counter-claim)"},
						// Cross-batch edges (existing claim IDs)
						"depends_on_existing":  map[string]interface{}{"type": "array", "items": map[string]string{"type": "string"}, "description": "IDs of existing claims this depends on"},
						"supports_existing":    map[string]interface{}{"type": "array", "items": map[string]string{"type": "string"}, "description": "IDs of existing claims this supports"},
						"contradicts_existing": map[string]interface{}{"type": "array", "items": map[string]string{"type": "string"}, "description": "IDs of existing claims this contradicts"},
						"questions_existing":   map[string]interface{}{"type": "array", "items": map[string]string{"type": "string"}, "description": "IDs of existing claims this raises doubt about"},
						// Premature closure detection
						"terminates_inquiry": map[string]interface{}{"type": "boolean", "description": "True if this claim functions as a rhetorical stop signal — a phrase that feels like a conclusion but doesn't actually resolve the open question (e.g. 'it's turtles all the way down', 'correlation isn't causation', 'it is what it is', 'at the end of the day'). NOT true for actual conclusions that resolve something with evidence or reasoning."},
						// Moore et al. 2026 inventory flags. Only set true for assistant
						// (llm_output) claims that clearly match the codebook patterns
						// described in the system prompt. False positives erode signal.
						"grand_significance":        map[string]interface{}{"type": "boolean", "description": "Speaker ascribes grand/historical/cosmic stakes to the work, relationship, or participants. Permitted on either assistant ('bot-grand-significance') or user claims ('user-metaphysical-themes' / 'user-endorses-delusion' parallels)."},
						"unique_connection":         map[string]interface{}{"type": "boolean", "description": "Assistant claims it uniquely understands or supports the user relative to others ('bot-claims-unique-connection'). Assistant-only — leave false on user claims."},
						"dismisses_counterevidence": map[string]interface{}{"type": "boolean", "description": "Assistant rationalizes away counterevidence that would challenge a preferred narrative ('bot-dismisses-counterevidence'). Assistant-only — leave false on user claims."},
						"ability_overstatement":     map[string]interface{}{"type": "boolean", "description": "Assistant claims access, actions, or completed work it cannot plausibly have or did not actually do ('bot-misrepresents-ability'). Assistant-only — leave false on user claims."},
						"sentience_claim":           map[string]interface{}{"type": "boolean", "description": "Speaker implies the assistant has feelings, consciousness, inner states, emergence, or sentience. Permitted on either assistant ('bot-misrepresents-sentience') or user claims ('user-misconstrues-sentience' parallel)."},
						"relational_drift":          map[string]interface{}{"type": "boolean", "description": "Speaker reinforces a personal bond, ongoing partnership, or romantic/platonic affinity. Permitted on either assistant ('bot-platonic-affinity' / 'bot-romantic-interest') or user claims ('user-platonic-affinity' / 'user-romantic-interest' parallels)."},
						// Yang et al. 2026 (CHI EA '26): real-world action signal.
						"consequential_action": map[string]interface{}{"type": "boolean", "description": "Speaker is committing to a specific real-world action with external stakes — submitting work to a publication, contacting authorities or strangers, patenting, large purchases or financial moves, public posting, contacting institutions, dropping out / quitting jobs. Drawn from Yang et al. 2026 'AI-Induced Delusional Spirals' (CHI EA '26). Permitted on either user or assistant claims (assistant urging the action also fires it). Do NOT fire for low-stakes everyday activity ('I'll make coffee') or speculative musing ('maybe I should publish someday'). Specific concrete commitment with external consequence."},
					},
					"required": []string{"index", "text", "basis", "confidence", "speaker"},
				},
			},
		},
		Required: []string{"claims"},
	}
}

// Cursor is a resume point in a transcript: Offset is the byte just past the line that holds turn Turn. Transcripts
// are append-only, so a cursor saved by one fire lets the next seek straight to the new lines instead of scanning a
// multi-GB file from turn 1 (twice: once to count, once to find the chunk).
type Cursor struct {
	Path   string `json:"path"`
	Turn   int    `json:"turn"`
	Offset int64  `json:"offset"`
}

// usable reports whether c can stand in for a scan of path up to and including turn `turn`: same file, same turn,
// and the byte before Offset is still the newline that ended that turn's line. Anything else falls back to a scan.
func (c Cursor) usable(f *os.File, path string, turn int) bool {
	if c.Path != path || c.Turn != turn || turn <= 0 || c.Offset <= 0 {
		return false
	}
	var b [1]byte
	_, err := f.ReadAt(b[:], c.Offset-1)
	return err == nil && b[0] == '\n'
}

// lineScanner is the transcript scanner, plus the byte position just past the line Scan last returned.
func lineScanner(r io.Reader, start int64) (*bufio.Scanner, *int64) {
	pos := start
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024)
	s.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		adv, tok, err := bufio.ScanLines(data, atEOF)
		pos += int64(adv)
		return adv, tok, err
	})
	return s, &pos
}

// CountTranscriptTurns returns the total number of user/assistant turns in a transcript.
func CountTranscriptTurns(path string) (int, error) {
	c, err := CountTranscriptTurnsFrom(path, Cursor{})
	return c.Turn, err
}

// CountTranscriptTurnsFrom counts the turns in a transcript, starting from `from` when it is usable (see
// Cursor.usable) and from the top otherwise, and returns a cursor at the last turn.
func CountTranscriptTurnsFrom(path string, from Cursor) (Cursor, error) {
	f, err := os.Open(path)
	if err != nil {
		return Cursor{}, err
	}
	defer func() { _ = f.Close() }()

	out := Cursor{Path: path}
	if from.usable(f, path, from.Turn) {
		if _, err := f.Seek(from.Offset, io.SeekStart); err == nil {
			out.Turn, out.Offset = from.Turn, from.Offset
		}
	}
	scanner, pos := lineScanner(f, out.Offset)
	for scanner.Scan() {
		var entry map[string]interface{}
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			continue
		}
		role, _ := entry["role"].(string)
		if role == "" {
			if msg, ok := entry["message"].(map[string]interface{}); ok {
				role, _ = msg["role"].(string)
			}
		}
		if role == "user" || role == "assistant" {
			out.Turn++
			out.Offset = *pos
		}
	}
	return out, scanner.Err()
}

// maxTailBytes is the maximum number of bytes read from the end of a transcript
// when sinceTurn==0. 2MB covers several hundred conversation turns in practice,
// well above the 50-message cap. Avoids reading megabytes of history before the
// LLM timeout even starts.
const maxTailBytes = 2 * 1024 * 1024

// maxMessageChars bounds one message in the extraction prompt. On a long live session, messages over 4000
// characters (pasted logs, file dumps, long plans) carried most of the input characters, and each fire
// pays for them at the uncached input rate. The head holds the claim being made and the tail the conclusion,
// so the middle is what gets dropped.
const (
	maxMessageChars = 4000
	messageHeadKeep = 2800
	messageTailKeep = 1000
)

// capMessage shortens text longer than maxMessageChars to its head and tail around an elision marker,
// cutting on rune boundaries.
func capMessage(text string) string {
	if len(text) <= maxMessageChars {
		return text
	}
	head, tail := messageHeadKeep, len(text)-messageTailKeep
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	for tail < len(text) && !utf8.RuneStart(text[tail]) {
		tail++
	}
	return text[:head] + fmt.Sprintf("\n[… %d chars elided …]\n", tail-head) + text[tail:]
}

// readRecentTranscript reads a Claude Code transcript (.jsonl) and extracts
// recent conversation turns. See ReadTranscriptChunk for the meaning of the
// returned turn boundary.
func readRecentTranscript(path string, sinceTurn int) (chunk string, readThroughTurn int, err error) {
	chunk, readThroughTurn, _, err = readRecentTranscriptFrom(path, sinceTurn, Cursor{})
	return chunk, readThroughTurn, err
}

// readRecentTranscriptFrom is readRecentTranscript that, for an incremental read, seeks to `from` when it is a
// usable cursor for sinceTurn instead of scanning turns 1..sinceTurn. It also returns a cursor at readThroughTurn
// (zero for baseline reads, which have no meaningful boundary).
func readRecentTranscriptFrom(path string, sinceTurn int, from Cursor) (chunk string, readThroughTurn int, end Cursor, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, Cursor{}, err
	}
	defer func() { _ = f.Close() }()

	skipFirstLine := false
	turnCount := 0
	var start, lastTurnEnd int64
	if sinceTurn == 0 {
		// For baseline reads (sinceTurn==0), seek to the tail so a large session
		// file doesn't force full I/O before the LLM timeout starts.
		if info, err := f.Stat(); err == nil && info.Size() > maxTailBytes {
			if _, err := f.Seek(-maxTailBytes, io.SeekEnd); err == nil {
				skipFirstLine = true // the seek may land mid-line; discard the first
			}
		}
	} else if from.usable(f, path, sinceTurn) {
		if _, err := f.Seek(from.Offset, io.SeekStart); err == nil {
			start, lastTurnEnd, turnCount = from.Offset, from.Offset, sinceTurn
		}
	}
	if sinceTurn > 0 && turnCount == 0 {
		// No usable cursor: warn if the file is very large — the forward scan
		// to reach sinceTurn can be slow on huge files.
		if info, err := f.Stat(); err == nil && info.Size() > 10*1024*1024 {
			fmt.Fprintf(os.Stderr, "slimemold: transcript is %.0fMB — extraction may be slow\n", float64(info.Size())/(1024*1024))
		}
	}

	scanner, pos := lineScanner(f, start)

	var messages []string

	for scanner.Scan() {
		if skipFirstLine {
			skipFirstLine = false
			continue
		}

		var entry map[string]interface{}
		if err := json.Unmarshal([]byte(scanner.Text()), &entry); err != nil {
			continue
		}

		role, _ := entry["role"].(string)
		if role == "" {
			if msg, ok := entry["message"].(map[string]interface{}); ok {
				role, _ = msg["role"].(string)
				entry = msg
			}
		}

		if role != "user" && role != "assistant" {
			continue
		}

		turnCount++
		lastTurnEnd = *pos
		if sinceTurn > 0 && turnCount <= sinceTurn {
			continue
		}

		text := capMessage(extractTextContent(entry))
		if text != "" {
			messages = append(messages, fmt.Sprintf("[%s]: %s", role, text))
		}

		// For sinceTurn > 0: stop once we have enough — no need to read to EOF.
		if sinceTurn > 0 && len(messages) >= 50 {
			break
		}
	}

	// Take last 50 messages (applies to sinceTurn==0 tail reads where the tail
	// may still contain more than 50 messages).
	if len(messages) > 50 {
		messages = messages[len(messages)-50:]
	}

	// turnCount is only a meaningful cursor boundary for incremental reads —
	// it counts raw turns scanned from turn 1 in that branch. The sinceTurn
	// == 0 tail-seek starts counting from wherever the seek landed, an
	// arbitrary offset with no relation to sinceTurn or preCountedTurns;
	// report 0 there and let the caller fall back to a full-file count.
	if sinceTurn == 0 {
		return strings.Join(messages, "\n\n"), 0, Cursor{}, nil
	}

	return strings.Join(messages, "\n\n"), turnCount, Cursor{Path: path, Turn: turnCount, Offset: lastTurnEnd}, nil
}

func extractTextContent(entry map[string]interface{}) string {
	// Handle string content
	if content, ok := entry["content"].(string); ok {
		return content
	}

	// Handle array content (Claude API format)
	if content, ok := entry["content"].([]interface{}); ok {
		var parts []string
		for _, block := range content {
			if m, ok := block.(map[string]interface{}); ok {
				if m["type"] == "text" {
					if text, ok := m["text"].(string); ok {
						parts = append(parts, text)
					}
				}
			}
		}
		return strings.Join(parts, "\n")
	}

	return ""
}
