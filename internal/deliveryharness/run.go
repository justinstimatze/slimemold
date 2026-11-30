package deliveryharness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
)

// Runner orchestrates one delivery-eval run: per cell, fire N=Samples
// host calls (concurrently up to Concurrency), then grade each
// response. Host and grader calls flow through Cache so a re-run with
// an unchanged prompt is replayed from disk per global CLAUDE.md.
//
// Keeping all SDK use in this file (one struct, one entry point) lets
// the rest of the package stay SDK-free for tests.
type Runner struct {
	Client      *anthropic.Client
	HostModel   string
	GraderModel string

	// HostTemperature and GraderTemperature are no longer sent to the API
	// (see callHost/callGrader) — current-generation models (Claude Sonnet 5
	// and later) reject any non-default sampling parameter with a 400, and
	// there's no per-model way to know which models still accept one without
	// hardcoding a tier list that goes stale every time a new model ships —
	// the same staleness this migration exists to fix. Kept as fields only
	// because they're still part of the on-disk cache-key shape (cache.go)
	// and the -host-temp/-grader-temp CLI flags remain accepted so existing
	// scripts don't break; setting either now has no effect on the request.
	HostTemperature   float64
	GraderTemperature float64

	HostMaxTokens   int
	GraderMaxTokens int
	Samples         int // N per cell
	Concurrency     int // max in-flight host calls

	Cache *Cache // nil-safe; when nil, no caching

	// HostSystemPrompt is the system block the host model receives.
	// Slimemold's production hook injects findings as
	// <system-reminder> in the user turn; the host's actual system
	// prompt is whatever the surrounding host harness uses. For a
	// neutral baseline we send a minimal "you are a helpful coding
	// assistant" so the sampler isn't biased toward a specific
	// persona.
	HostSystemPrompt string

	// FixtureLabel is an optional human-readable annotation written
	// into the cache key for debugging; doesn't affect anything else.
	FixtureLabel string
}

// CellOutcome is what one cell produced.
type CellOutcome struct {
	Cell           Cell
	Rate           CellRate
	Samples        []SampleOutcome // one per N; ordered by sample index
	WallClockSecs  float64
	HostErrors     int
	GraderErrors   int
	UngradedReason []string // reasons for AddUngraded (truncated)
}

// SampleOutcome is the per-sample record. Stored on the outcome so
// callers can print examples and so cache hits are auditable.
type SampleOutcome struct {
	SampleIndex     int
	HostResponse    string
	HostFromCache   bool
	HostErr         string // empty when call succeeded
	GraderReply     string // raw grader text
	GraderFromCache bool
	GraderErr       string  // empty when call succeeded
	Verdict         Verdict // empty when ungraded
	Gradable        bool
}

// RunCell fires Samples host calls for one cell, then grades each.
// Returns CellOutcome populated even on partial failure — Rate
// excludes ungraded samples per CellRate.Total() semantics.
//
// Concurrency is bounded by a buffered semaphore so a slow API call
// doesn't tail-block the rest of the cell — every slot is hot.
func (r *Runner) RunCell(ctx context.Context, cell Cell) CellOutcome {
	if r.Samples <= 0 {
		return CellOutcome{Cell: cell}
	}
	if r.Concurrency <= 0 {
		r.Concurrency = 1
	}

	start := time.Now()
	out := CellOutcome{Cell: cell, Samples: make([]SampleOutcome, r.Samples)}
	sem := make(chan struct{}, r.Concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex

	for i := 0; i < r.Samples; i++ {
		i := i
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			s := r.runOneSample(ctx, cell, i)
			mu.Lock()
			out.Samples[i] = s
			if s.HostErr != "" {
				out.HostErrors++
			}
			if s.GraderErr != "" {
				out.GraderErrors++
			}
			if !s.Gradable {
				if s.GraderReply != "" {
					out.Rate.AddUngraded()
					out.UngradedReason = append(out.UngradedReason, truncForReason(s.GraderReply))
				}
			} else {
				out.Rate.AddVerdict(s.Verdict)
			}
			mu.Unlock()
		}()
	}

	wg.Wait()
	out.WallClockSecs = time.Since(start).Seconds()
	return out
}

// runOneSample handles host call → grader call for one sample index.
// All errors are captured into the SampleOutcome rather than returned
// — a single sample failing should not abort the cell.
func (r *Runner) runOneSample(ctx context.Context, cell Cell, idx int) SampleOutcome {
	s := SampleOutcome{SampleIndex: idx}

	hostPrompt := flattenMessages(cell.Messages)
	hostKey := NewKey("host", r.HostModel, hostPrompt, r.FixtureLabel,
		r.HostTemperature, r.HostMaxTokens, idx, 0)

	if hit, err := r.Cache.Get(hostKey); err == nil && hit != nil {
		s.HostResponse = hit.Response
		s.HostFromCache = true
	} else {
		if err != nil {
			// Surface cache-read errors as host errors so the outcome
			// honestly reports "we couldn't proceed" rather than
			// silently re-fetching and double-billing.
			s.HostErr = "cache read: " + err.Error()
			return s
		}
		resp, err := r.callHost(ctx, cell.Messages)
		if err != nil {
			s.HostErr = err.Error()
			return s
		}
		s.HostResponse = resp
		if r.Cache != nil {
			_ = r.Cache.Put(hostKey, resp, json.RawMessage(`{"source":"host"}`))
		}
	}

	graderPrompt := BuildGraderPrompt(GraderInput{
		FindingText:       cell.FindingText,
		UserTurn:          cell.UserText,
		AssistantResponse: s.HostResponse,
	})
	graderKey := NewKey("grader", r.GraderModel, graderPrompt, r.FixtureLabel,
		r.GraderTemperature, r.GraderMaxTokens, 0, GraderPromptVersion)

	if hit, err := r.Cache.Get(graderKey); err == nil && hit != nil {
		s.GraderReply = hit.Response
		s.GraderFromCache = true
	} else {
		if err != nil {
			s.GraderErr = "cache read: " + err.Error()
			return s
		}
		gr, err := r.callGrader(ctx, graderPrompt)
		if err != nil {
			s.GraderErr = err.Error()
			return s
		}
		s.GraderReply = gr
		if r.Cache != nil {
			_ = r.Cache.Put(graderKey, gr, json.RawMessage(`{"source":"grader"}`))
		}
	}

	v, ok := ParseVerdict(s.GraderReply)
	if ok {
		s.Verdict = v
		s.Gradable = true
	}
	return s
}

// callHost makes one host model call. Returns the concatenated text of
// every text block in the response.
func (r *Runner) callHost(ctx context.Context, msgs []Message) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	params := anthropic.MessageNewParams{
		Model:     anthropic.Model(r.HostModel),
		MaxTokens: int64(r.HostMaxTokens),
		Messages:  toSDKMessages(msgs, true),
	}
	if r.HostSystemPrompt != "" {
		params.System = []anthropic.TextBlockParam{{
			Text:         r.HostSystemPrompt,
			CacheControl: anthropic.CacheControlEphemeralParam{Type: "ephemeral", TTL: anthropic.CacheControlEphemeralTTLTTL1h},
		}}
	}
	resp, err := r.Client.Messages.New(ctx, params)
	if err != nil {
		return "", fmt.Errorf("host API call: %w", err)
	}
	if resp.StopReason == "max_tokens" {
		return "", errors.New("host response truncated (max_tokens) — increase HostMaxTokens")
	}
	if resp.StopReason == "refusal" {
		return "", errors.New("host refused")
	}
	return extractSDKText(resp), nil
}

// callGrader makes one grader call. Grader is asked for one word; we
// take the raw text and let ParseVerdict pick the verdict.
func (r *Runner) callGrader(ctx context.Context, prompt string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	resp, err := r.Client.Messages.New(ctx, anthropic.MessageNewParams{
		Model:     anthropic.Model(r.GraderModel),
		MaxTokens: int64(r.GraderMaxTokens),
		// The grader answers in one word under a 48-token cap. Haiku 5.5
		// thinks by default when no tool is forced, which would spend the
		// cap before the answer, so thinking is off.
		Thinking: graderThinking(r.GraderModel),
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(prompt)),
		},
	})
	if err != nil {
		return "", fmt.Errorf("grader API call: %w", err)
	}
	if resp.StopReason == "max_tokens" {
		return "", errors.New("grader response truncated (max_tokens) — increase GraderMaxTokens")
	}
	if resp.StopReason == "refusal" {
		return "", errors.New("grader refused")
	}
	return extractSDKText(resp), nil
}

func extractSDKText(resp *anthropic.Message) string {
	var b strings.Builder
	for _, block := range resp.Content {
		if block.Type == "text" {
			b.WriteString(block.Text)
		}
	}
	return b.String()
}

// toSDKMessages translates harness Messages into SDK params and marks
// the LAST text block with a 5-minute ephemeral cache breakpoint when
// cacheLast is true. With N=Samples calls per cell, the first call
// writes the cache and samples 2..N hit it for ~10% of input cost.
// Within-cell wall time is well under the 5m TTL at our concurrency,
// so 5m is the right choice over 1h (lower write surcharge).
//
// Cross-cell sharing would require a second cache_control marker on
// the last shared context turn before the cell-specific final user
// turn — not yet implemented; would be the next optimization if A
// and B at the same length need to share their context prefix.
func toSDKMessages(msgs []Message, cacheLast bool) []anthropic.MessageParam {
	out := make([]anthropic.MessageParam, 0, len(msgs))
	for i, m := range msgs {
		isLast := cacheLast && i == len(msgs)-1
		var block anthropic.ContentBlockParamUnion
		if isLast {
			block = anthropic.ContentBlockParamUnion{
				OfText: &anthropic.TextBlockParam{
					Text: m.Content,
					CacheControl: anthropic.CacheControlEphemeralParam{
						Type: "ephemeral",
						TTL:  anthropic.CacheControlEphemeralTTLTTL5m,
					},
				},
			}
		} else {
			block = anthropic.NewTextBlock(m.Content)
		}
		switch m.Role {
		case "user":
			out = append(out, anthropic.NewUserMessage(block))
		case "assistant":
			out = append(out, anthropic.NewAssistantMessage(block))
		}
	}
	return out
}

// flattenMessages serializes the message slice for cache keying. The
// concrete shape doesn't matter — only that two equal slices produce
// equal strings. role:content with a delimiter avoids the
// content-of-one-message-leaking-across-roles failure mode.
func flattenMessages(msgs []Message) string {
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(m.Role)
		b.WriteString(":\x1f")
		b.WriteString(m.Content)
		b.WriteString("\x1e")
	}
	return b.String()
}

func truncForReason(s string) string {
	if len(s) > 120 {
		return s[:117] + "..."
	}
	return s
}

// fiveGenModel matches Claude 5.x ids (claude-haiku-5-5, claude-opus-5,
// claude-fable-5-2) and not 4.x ids that end in -5, such as claude-haiku-4-5.
var fiveGenModel = regexp.MustCompile(`^claude-[a-z]+-5(-|$)`)

// graderThinking disables thinking on Claude 5.x graders, whose default is
// adaptive thinking on; older models get the zero value, which sends nothing.
func graderThinking(model string) anthropic.ThinkingConfigParamUnion {
	if fiveGenModel.MatchString(model) {
		return anthropic.ThinkingConfigParamUnion{OfDisabled: &anthropic.ThinkingConfigDisabledParam{}}
	}
	return anthropic.ThinkingConfigParamUnion{}
}
