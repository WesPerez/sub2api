package service

import (
	"fmt"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

// The original client key identifies the thread. Only the provider's prompt
// cache hint changes. Never use these entries for routing or replay admission.
type agentPromptCache struct {
	mu      sync.Mutex // serialize candidate reservation and compare-and-swap
	entries sessionMemoryCache
}

type agentPromptBinding struct {
	active     string
	trial      string
	retryAfter time.Time
	expires    time.Time
}

func (b agentPromptBinding) sessionExpiresAt() time.Time           { return b.expires }
func (b agentPromptBinding) sessionCost() int                      { return len(b.active) + len(b.trial) }
func (b agentPromptBinding) cloneSessionValue() sessionMemoryValue { return b }

// A retry may cross accounts, but must match the prior dispatch's provider,
// client scope and active key. Empty active means the unmodified client key.
type agentPromptVersion struct {
	scope  string
	active string
}

type agentPromptAttempt struct {
	stage      byte
	prior      agentPromptVersion
	version    agentPromptVersion
	timeout    bool
	completed  bool
	trial      string
	action     string
	readTokens int
}

func (w *RouterFirstOutput) SetPromptStage(stage byte) { w.prompt.stage = stage }
func (w *RouterFirstOutput) ClearPromptTimeout()       { w.prompt.timeout = false }

// Only called at the native response-header deadline, after Do returned.
// GetConn may run several times before a single successful write.
func (w *RouterFirstOutput) notePromptHeaderTimeout() {
	if w.prompt.stage == '1' && w.prompt.version.scope != "" {
		w.prompt.timeout = true
	}
}

func (w *RouterFirstOutput) InheritPromptTimeout(first *RouterFirstOutput) {
	if !first.prompt.timeout || first.Observed() || first.Damaged() || first.StreamOpened() ||
		first.Incomplete() || first.ConfirmedEmpty() || !first.SharedDeadline() {
		return
	}
	t := first.transport.Load()
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.tries == 1 && t.writes == 1 && t.sent >= 0 && !t.writeFailed && t.returned >= t.sent &&
		t.status == 0 && t.first < 0 && !t.sawByte {
		w.prompt.prior = first.prompt.version
	}
}

func (cache *agentPromptCache) load(scope string) agentPromptBinding {
	entry, _ := cache.entries.Load(scope)
	binding, _ := entry.(agentPromptBinding)
	return binding
}

// Inputs have passed the handler's original-body safety checks. Recheck the
// final wire identity and reject duplicate or custom keys before editing.
func agentPromptField(body []byte) (gjson.Result, bool) {
	var key, meta gjson.Result
	var model, stream, store bool
	ok := true
	parseRawJSONView(body).ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "prompt_cache_key":
			ok = !key.Exists() && v.Type == gjson.String && len(v.Raw) == 38
			key = v
		case "client_metadata":
			ok = !meta.Exists() && v.IsObject()
			meta = v
		case "model":
			ok = !model && v.Str == "gpt-6.3-astra"
			model = true
		case "stream":
			ok = !stream && v.Type == gjson.True
			stream = true
		case "store":
			ok = !store && v.Type == gjson.False
			store = true
		case "previous_response_id", "conversation", "context_management":
			ok = v.Type == gjson.Null
		case "background":
			ok = v.Type == gjson.False
		}
		return ok
	})
	if !ok || !model || !store || !stream || len(key.Str) != 36 {
		return gjson.Result{}, false
	}
	var thread, session bool
	meta.ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "thread_id":
			ok = !thread && v.Str == key.Str
			thread = true
		case "session_id":
			ok = !session && v.Str == key.Str
			session = true
		}
		return ok
	})
	if !ok || !thread || !session {
		return gjson.Result{}, false
	}
	id, err := uuid.Parse(key.Str)
	return key, err == nil && id != uuid.Nil && id.String() == key.Str
}

func (cache *agentPromptCache) wireBody(w *RouterFirstOutput, c *gin.Context, account *Account, body []byte) []byte {
	p := &w.prompt
	if !w.SharedDeadline() || (p.stage != '1' && p.stage != '2') ||
		account == nil || !account.IsOpenAIApiKey() || account.IsOpenAIPassthroughEnabled() ||
		c == nil || c.Request == nil || len(c.Request.Header.Values(openAICodexTurnStateHeader)) != 0 ||
		c.Request.Context().Err() != nil {
		return body
	}
	keyID, groupID := getAPIKeyIDFromContext(c), getOpenAIGroupIDFromContext(c)
	if keyID <= 0 || groupID <= 0 {
		return body
	}
	key, ok := agentPromptField(body)
	if !ok {
		return body
	}
	scope := HashUsageRequestPayload([]byte(fmt.Sprintf("%d/%d/%s", keyID, groupID, key.Str)))
	if p.version.scope == "" {
		cache.selectKey(p, scope, time.Now())
	}
	if scope != p.version.scope {
		return body
	}
	next := p.trial
	if next == "" {
		next = p.version.active
	}
	if next == "" {
		return body
	}
	edit, valid := newJSONSpanEdit(key, `"`+next+`"`)
	if valid {
		if out, applied := applyJSONSpanEdits(body, []jsonSpanEdit{edit}); applied {
			return out
		}
	}
	// A splice failure must never publish a key that was not sent.
	*p = agentPromptAttempt{}
	return body
}

// Reuse the existing short failure horizon. A flapping thread cannot pay for
// a new cold prefix on each of the client's back-to-back retries.
const agentPromptCooldown = 90 * time.Second

func (cache *agentPromptCache) selectKey(p *agentPromptAttempt, scope string, now time.Time) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	b := cache.load(scope)
	p.version = agentPromptVersion{scope: scope, active: b.active}
	p.action = "original"
	p.readTokens = -1 // no successful terminal with usage yet
	if b.active != "" {
		p.action = "reuse"
	}
	if p.stage != '2' || p.prior != p.version {
		return
	}
	if now.Before(b.retryAfter) {
		p.action = "cooldown"
		return
	}
	candidate, err := uuid.NewRandom()
	if err != nil {
		return
	}
	b.trial = candidate.String()
	b.retryAfter = now.Add(agentPromptCooldown)
	b.expires = now.Add(openaiStickySessionTTL)
	cache.entries.Store(scope, b)
	p.trial, p.action = b.trial, "trial"
}

// Called after the native SSE writer flushes a successful terminal. An older
// stream cannot roll back the winner or promote a superseded candidate.
func (cache *agentPromptCache) confirm(w *RouterFirstOutput, readTokens int) {
	p := &w.prompt
	p.readTokens = readTokens
	if p.version.scope == "" || !p.completed || !w.product.Load() || w.Damaged() || w.Incomplete() ||
		w.ConfirmedEmpty() || (p.trial == "" && p.version.active == "") {
		return
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	b := cache.load(p.version.scope)
	if b.active != p.version.active {
		return
	}
	now := time.Now()
	if p.trial != "" {
		if b.trial != p.trial {
			return
		}
		b.active, b.trial = p.trial, ""
		b.retryAfter = now.Add(agentPromptCooldown)
		p.action = "adopted"
	} else if b.expires.Sub(now) > openaiStickySessionTTL/2 {
		return
	}
	b.expires = now.Add(openaiStickySessionTTL)
	cache.entries.Store(p.version.scope, b)
}
