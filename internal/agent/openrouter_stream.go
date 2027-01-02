package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Thinking for CascadeAgent: a streaming chat request to OpenRouter (GPT-6 Luna by default).

const (
	openRouterBase        = "https://openrouter.ai"
	llmFirstTokenTimeout  = 4 * time.Second
	llmTotalTimeout       = 25 * time.Second
	llmAskAgainAfter      = 1300 * time.Millisecond // the slowest 10% of answers start later than this
	llmMaxTokens          = 700
	llmProviderPreference = "latency"
)

// providerPrefs: OpenRouter's provider settings for one request. Only providers that don't keep or train on the conversation.
// order is for GPT Terra (see Providers); other models keep OpenRouter's fastest-first sorting. again: the first answer is late
// or failed. A slow provider is slow for both requests, so the second one starts at the next provider.
func providerPrefs(model string, order []string, again bool) map[string]any {
	p := map[string]any{"data_collection": "deny"}
	if model != testedModel {
		p["sort"] = llmProviderPreference // the fastest first
		return p
	}
	if len(order) == 0 {
		order = standardOrder
	}
	if again {
		order = append(slices.Clone(order[1:]), order[0])
	}
	p["order"] = order
	p["allow_fallbacks"] = true
	return p
}

type llmConfig struct {
	apiKey, model, spare, effort string
	tools                        []map[string]any
	base                         string
	http                         *http.Client
	providers                    *Providers
	order                        []string // providers for GPT Terra, the first choice first; fixed when the call starts
	watched                      bool     // tell providers whether the answer was late
	again                        bool     // the first answer is late or failed: ask the next provider
	only                         string   // tests: this provider and no other
	stay                         bool     // the caller's last line looks misheard: don't let it end the call (see looksMisheard)
}

// errNoGoodbye: the model wanted to end the call although the caller only gave a short, unclear answer.
var errNoGoodbye = errors.New("end_call after an unclear answer")

const stayCue = "The caller has not said goodbye and is still on the line; their last line was probably misheard. Don't end the call. If you understand what they said, go on with it; if not, ask your last question again in other words, in one short sentence."

type llmCall struct{ ID, Name, Args string }

type llmUsage struct {
	prompt, cached, output int
	cost                   float64
}

type llmResult struct {
	text  string
	calls []llmCall
	usage llmUsage
	model string
	err   error

	provider string
	tries    int
	asked    string // the provider that was asked first, for GPT Terra
}

// sayField is added to every tool: the words that go with it. The model rarely speaks in the same message as a tool call, so
// without this the caller would hear silence (or a filler) and wait for a second answer. The model fills in the fields in
// alphabetical order, whatever order they are declared in, so the name must sort before all others for the words to come
// first. ("_say" does too, but with it the model ended calls by mistake three times as often.)
const sayField = "aloud"

const (
	saySaves = "What you say to the caller now, in their language. This tool only saves something, so this is your whole reply to what they just said, with your next question if you have one. Never mention saving or notes."
	sayEnds  = "Your short, warm goodbye to the caller, in their language."
	sayLooks = "One short, natural line to the caller in their language while you do this, like someone checking something. Don't give the result yet."
)

// llmTools wraps the compiled tool declarations in the OpenAI format, each with the "say" field first.
func llmTools(tools []ToolDeclaration) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		f := map[string]any{"name": t.Name, "parameters": withSay(t)}
		if t.Description != "" {
			f["description"] = t.Description
		}
		out = append(out, map[string]any{"type": "function", "function": f})
	}
	return out
}

func withSay(t ToolDeclaration) json.RawMessage {
	var s map[string]json.RawMessage
	if json.Unmarshal(t.Parameters, &s) != nil || s == nil {
		s = map[string]json.RawMessage{"type": json.RawMessage(`"object"`)}
	}
	text := sayLooks
	if t.Name == "end_call" {
		text = sayEnds
	} else if recordOnlyTools[t.Name] {
		text = saySaves
	}
	field, _ := json.Marshal(map[string]string{"type": "string", "description": text})
	props := bytes.TrimSpace(s["properties"])
	if len(props) < 2 || props[0] != '{' {
		props = []byte("{}")
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, `{%q:%s`, sayField, field)
	if rest := bytes.TrimSpace(props[1:]); !bytes.HasPrefix(rest, []byte("}")) {
		b.WriteByte(',')
	}
	b.Write(props[1:])
	s["properties"] = b.Bytes()
	var required []string
	_ = json.Unmarshal(s["required"], &required)
	s["required"], _ = json.Marshal(append([]string{sayField}, required...))
	raw, err := json.Marshal(s)
	if err != nil {
		return t.Parameters
	}
	return raw
}

var sayStart = regexp.MustCompile(`^\s*\{\s*"(?:aloud|say)"\s*:\s*("(?:[^"\\]|\\.)*")`)

// saidIn returns the words of a tool call as soon as that field is complete.
func saidIn(args string) (string, bool) {
	m := sayStart.FindStringSubmatch(args)
	if m == nil {
		return "", false
	}
	var s string
	if json.Unmarshal([]byte(m[1]), &s) != nil {
		return "", false
	}
	return s, true
}

// think asks for the next reply and passes the words on as they arrive. If the first word is late or the request fails, the
// same question also goes out again (to another provider, and the third time to the second model), and the first one to answer is used. After the first
// word an error just ends the reply there. mayBeEmpty allows an answer without words or tools.
func think(ctx context.Context, c llmConfig, messages []map[string]any, mayBeEmpty bool, onText func(string)) llmResult {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	c.order = c.providers.usable(c.order)
	asked := ""
	if c.model == testedModel {
		asked = c.order[0]
	}
	reported := asked == "" || !c.watched
	report := func(late bool) {
		if !reported {
			reported = true
			c.providers.report(asked, late)
		}
	}
	models := []string{c.model, c.model}
	if c.spare != "" && c.spare != c.model {
		models = append(models, c.spare)
	}
	type answer struct {
		n int
		r llmResult
	}
	answers := make(chan answer, len(models))
	cancels := make([]context.CancelFunc, 0, len(models))
	var mu sync.Mutex
	winner := -1
	running := 0
	start := func(again bool) {
		n := len(cancels)
		tctx, cancel := context.WithCancel(ctx)
		cancels = append(cancels, cancel)
		running++
		claim := func() bool {
			mu.Lock()
			defer mu.Unlock()
			if winner < 0 {
				winner = n
			}
			return winner == n
		}
		c, model, messages := c, models[n], messages // they can change before a later try
		c.again = again
		go func() { answers <- answer{n, thinkOnce(tctx, c, model, messages, claim, onText)} }()
	}
	start(false)
	late := time.NewTimer(llmAskAgainAfter)
	defer late.Stop()
	for {
		select {
		case <-ctx.Done():
			return llmResult{err: ctx.Err()}
		case <-late.C:
			mu.Lock()
			waiting := winner < 0
			mu.Unlock()
			if waiting {
				report(true)
			}
			if waiting && len(cancels) < len(models) {
				start(true)
				late.Reset(llmAskAgainAfter)
			}
		case a := <-answers:
			running--
			a.r.tries, a.r.asked = len(cancels), asked
			mu.Lock()
			w := winner
			mu.Unlock()
			if w == a.n {
				report(false) // unless it was late
				a.r.err = nil
				return a.r
			}
			if w >= 0 {
				continue // this one was too late
			}
			if a.r.err == nil {
				if mayBeEmpty {
					return a.r
				}
				a.r.err = errors.New("empty answer")
			}
			again := true
			if errors.Is(a.r.err, errNoGoodbye) && c.stay { // ask once more, with a hint; that answer counts
				again = false // the provider was quick, and it remembers the prompt
				report(false)
				c.stay = false
				messages = append(slices.Clone(messages), map[string]any{"role": "system", "content": stayCue})
				models = slices.Insert(models, len(cancels), c.model)
			}
			report(true) // it failed
			if len(cancels) < len(models) {
				start(again)
			} else if running == 0 {
				return a.r
			}
		}
	}
}

func thinkOnce(parent context.Context, c llmConfig, model string, messages []map[string]any, claim func() bool, onText func(string)) (r llmResult) {
	r.model = model
	ctx, cancel := context.WithTimeout(parent, llmTotalTimeout)
	defer cancel()
	first := time.AfterFunc(llmFirstTokenTimeout, cancel)
	defer first.Stop()
	prefs := providerPrefs(model, c.order, c.again)
	if c.only != "" {
		prefs = map[string]any{"data_collection": "deny", "only": []string{c.only}, "allow_fallbacks": false}
	}
	payload := map[string]any{
		"model": model, "messages": messages, "stream": true, "max_tokens": llmMaxTokens,
		"usage":     map[string]any{"include": true},
		"reasoning": map[string]any{"effort": c.effort},
		"provider":  prefs,
	}
	if len(c.tools) > 0 {
		payload["tools"] = c.tools
	}
	body, err := json.Marshal(payload)
	if err != nil {
		r.err = err
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/api/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		r.err = err
		return
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		r.err = fmt.Errorf("model request: %w", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		r.err = fmt.Errorf("model request: HTTP %d: %.200s", resp.StatusCode, b)
		return
	}
	var text strings.Builder
	var spoke []bool // per tool call: its words were passed on
	rd := bufio.NewReaderSize(resp.Body, 1<<16)
	for {
		line, readErr := rd.ReadString('\n')
		if data, ok := strings.CutPrefix(strings.TrimSpace(line), "data: "); ok && strings.HasPrefix(data, "{") {
			var e struct {
				Provider string `json:"provider"`
				Error    *struct {
					Message string `json:"message"`
				} `json:"error"`
				Choices []struct {
					Delta struct {
						Content   string `json:"content"`
						ToolCalls []struct {
							Index    int    `json:"index"`
							ID       string `json:"id"`
							Function struct {
								Name      string `json:"name"`
								Arguments string `json:"arguments"`
							} `json:"function"`
						} `json:"tool_calls"`
					} `json:"delta"`
				} `json:"choices"`
				Usage *struct {
					Prompt  int     `json:"prompt_tokens"`
					Output  int     `json:"completion_tokens"`
					Cost    float64 `json:"cost"`
					Details struct {
						Cached int `json:"cached_tokens"`
					} `json:"prompt_tokens_details"`
				} `json:"usage"`
			}
			if json.Unmarshal([]byte(data), &e) == nil {
				if e.Error != nil {
					r.err = fmt.Errorf("model stream: %.200s", e.Error.Message)
				}
				if e.Provider != "" {
					r.provider = e.Provider
				}
				for _, ch := range e.Choices {
					if len(ch.Delta.ToolCalls) > 0 || ch.Delta.Content != "" {
						first.Stop()
						if t := ch.Delta.ToolCalls; c.stay && text.Len() == 0 && len(r.calls) == 0 && ch.Delta.Content == "" && t[0].Function.Name == "end_call" {
							r.err = errNoGoodbye // before the caller hears a word of it
							return
						}
						if !claim() {
							r.err = errors.New("another answer was faster")
							return
						}
					}
					for _, t := range ch.Delta.ToolCalls {
						if t.Index < 0 || t.Index > 15 {
							continue
						}
						for len(r.calls) <= t.Index {
							r.calls = append(r.calls, llmCall{})
							spoke = append(spoke, false)
						}
						call := &r.calls[t.Index]
						if t.ID != "" {
							call.ID = t.ID
						}
						call.Name += t.Function.Name
						call.Args += t.Function.Arguments
						if !spoke[t.Index] {
							if s, ok := saidIn(call.Args); ok {
								spoke[t.Index] = true
								if s = strings.TrimSpace(s); s != "" && strings.TrimSpace(text.String()) == "" {
									text.WriteString(s)
									onText(s + " ")
								}
							}
						}
					}
					if ch.Delta.Content != "" {
						text.WriteString(ch.Delta.Content)
						onText(ch.Delta.Content)
					}
				}
				if u := e.Usage; u != nil {
					r.usage = llmUsage{prompt: u.Prompt, cached: u.Details.Cached, output: u.Output, cost: u.Cost}
				}
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && r.err == nil {
				r.err = fmt.Errorf("model stream: %w", readErr)
			}
			break
		}
	}
	if r.err == nil && strings.TrimSpace(text.String()) == "" { // the words may not have been the first field
		for _, call := range r.calls {
			if s, _ := toolArgs(call.Args)[sayField].(string); strings.TrimSpace(s) != "" {
				text.WriteString(s)
				onText(s + " ")
				break
			}
		}
	}
	r.text = text.String()
	if c.stay || strings.HasSuffix(strings.TrimSpace(r.text), "?") { // a misheard line, or a question: keep the words, but stay on the line
		r.calls = slices.DeleteFunc(r.calls, func(call llmCall) bool { return call.Name == "end_call" })
	}
	if r.err != nil { // a tool call that was cut off must not run
		r.calls = nil
	}
	return
}
