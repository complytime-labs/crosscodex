package config

import (
	"maps"
	"math"
	"slices"
	"time"

	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

const (
	minLLMExtractionTimeout = 10 * time.Second
	maxLLMExtractionTimeout = 2 * time.Hour
	minLLMExtractionTemp    = 0.0
	maxLLMExtractionTemp    = 2.0
)

// LLMExtractionConfig configures best-effort control extraction by an LLM at
// catalog import: when the ingestion service returns a document with no
// recognisable structure (no headings, tables or numbered lines), crosscodex
// splits its text into chunks and asks the model for the controls in each
// chunk, one LLM call per chunk. An import that needs more than MaxChunks
// calls is refused before any call is made.
//
// Every field except Concurrency and Timeout is tenant-overridable through
// TenantOverrides; those two are global-only because the extraction worker
// pool and its deadline are shared by every tenant.
//
// Model is an alias the LLM gateway resolves. Like the analyzers' models, it
// is not checked against llm.allowed_models when the configuration loads:
// the LLM client refuses a model the tenant does not allow when the call is
// made.
type LLMExtractionConfig struct {
	// Enabled turns extraction on. When false, a document with no
	// recognisable structure is refused (ingestion fails it with reason
	// no_structure) and nothing is stored.
	Enabled bool `yaml:"enabled" json:"enabled"`
	// Model is the LLM model alias that extracts controls. Must not be empty.
	Model string `yaml:"model" json:"model"`
	// ChunkChars is how many characters of document text one LLM call
	// receives, 1000 to 100000.
	ChunkChars int `yaml:"chunk_chars" json:"chunk_chars"`
	// MaxChunks is the most chunks, and so LLM calls, one import may need,
	// 1 to 200. A longer document is refused before any call.
	MaxChunks int `yaml:"max_chunks" json:"max_chunks"`
	// MaxControlsPerChunk is the most controls one chunk's reply may hold,
	// 1 to 1000.
	MaxControlsPerChunk int `yaml:"max_controls_per_chunk" json:"max_controls_per_chunk"`
	// MaxTokens is the most tokens one reply may use, 256 to 65536.
	MaxTokens int `yaml:"max_tokens" json:"max_tokens"`
	// Temperature is the sampling temperature, 0 to 2.
	Temperature float64 `yaml:"temperature" json:"temperature"`
	// MaxStored is the most extraction records one tenant keeps, 1 to 100000.
	// A record is the stored result of one extraction, which a repeat import
	// of the same document reuses with no LLM call. When a new record takes a
	// tenant over the limit, the oldest records (by write time) are deleted:
	// first in, first out, and reuse does not refresh a record. After a
	// record is deleted, importing its document calls the LLM again, and the
	// model's output can differ, so the catalog may get a new ID.
	MaxStored int `yaml:"max_stored" json:"max_stored"`
	// TimeoutRetries is how many times one chunk's call is sent again after
	// it outlasted llm.timeout, 0 to 3; 0 (the default) never re-sends. A
	// timed-out call may already have been processed, and billed, by the
	// model's provider, so each re-send may bill it again; and a model server
	// may keep working on the abandoned call, so a re-send adds to its queue.
	// Enable it for a model server that is sometimes busy with other work
	// (such as analysis jobs) and whose calls cost nothing extra. Re-sends are
	// counted in the import's LLM calls, so one import makes at most
	// chunks x (2 + timeout_retries) calls. catalog.llm_extraction.timeout
	// still bounds the whole extraction.
	TimeoutRetries int `yaml:"timeout_retries" json:"timeout_retries"`
	// Concurrency is how many chunks are sent at once, 1 to 16. Global-only.
	// The default is 1, like worker.max_in_flight: match it to the model
	// server's parallel slots, because a call beyond them queues there and
	// llm.timeout has to cover that wait.
	Concurrency int `yaml:"concurrency" json:"concurrency"`
	// Timeout bounds one import's whole extraction, 10s to 2h. Global-only.
	Timeout time.Duration `yaml:"timeout" json:"timeout"`
	// TenantOverrides maps tenant IDs (pkg/tenant.ValidateTenantID) to
	// per-tenant settings. Nil fields inherit the global value.
	TenantOverrides map[string]LLMExtractionOverride `yaml:"tenant_overrides" json:"tenant_overrides"`
}

// LLMExtractionOverride is one tenant's LLM extraction settings. Concurrency
// and Timeout are absent: they are global-only, and a file that sets them
// here is refused as an unknown key.
type LLMExtractionOverride struct {
	Enabled             *bool    `yaml:"enabled" json:"enabled"`
	Model               *string  `yaml:"model" json:"model"`
	ChunkChars          *int     `yaml:"chunk_chars" json:"chunk_chars"`
	MaxChunks           *int     `yaml:"max_chunks" json:"max_chunks"`
	MaxControlsPerChunk *int     `yaml:"max_controls_per_chunk" json:"max_controls_per_chunk"`
	MaxTokens           *int     `yaml:"max_tokens" json:"max_tokens"`
	Temperature         *float64 `yaml:"temperature" json:"temperature"`
	MaxStored           *int     `yaml:"max_stored" json:"max_stored"`
	TimeoutRetries      *int     `yaml:"timeout_retries" json:"timeout_retries"`
}

// LLMExtractionTenantConfig holds the resolved LLM extraction settings for a
// tenant, including the global-only Concurrency and Timeout.
type LLMExtractionTenantConfig struct {
	Enabled             bool
	Model               string
	ChunkChars          int
	MaxChunks           int
	MaxControlsPerChunk int
	MaxTokens           int
	Temperature         float64
	MaxStored           int
	TimeoutRetries      int
	Concurrency         int
	Timeout             time.Duration
}

// ForTenant returns the effective LLM extraction settings for a tenant.
// Fields set in TenantOverrides take precedence; nil fields inherit global
// values.
func (c *LLMExtractionConfig) ForTenant(tenantID string) LLMExtractionTenantConfig {
	tc := LLMExtractionTenantConfig{
		Enabled: c.Enabled, Model: c.Model, ChunkChars: c.ChunkChars, MaxChunks: c.MaxChunks,
		MaxControlsPerChunk: c.MaxControlsPerChunk, MaxTokens: c.MaxTokens, Temperature: c.Temperature,
		MaxStored: c.MaxStored, TimeoutRetries: c.TimeoutRetries, Concurrency: c.Concurrency, Timeout: c.Timeout,
	}
	if o, ok := c.TenantOverrides[tenantID]; ok {
		if o.Enabled != nil {
			tc.Enabled = *o.Enabled
		}
		if o.Model != nil {
			tc.Model = *o.Model
		}
		if o.ChunkChars != nil {
			tc.ChunkChars = *o.ChunkChars
		}
		if o.MaxChunks != nil {
			tc.MaxChunks = *o.MaxChunks
		}
		if o.MaxControlsPerChunk != nil {
			tc.MaxControlsPerChunk = *o.MaxControlsPerChunk
		}
		if o.MaxTokens != nil {
			tc.MaxTokens = *o.MaxTokens
		}
		if o.Temperature != nil {
			tc.Temperature = *o.Temperature
		}
		if o.MaxStored != nil {
			tc.MaxStored = *o.MaxStored
		}
		if o.TimeoutRetries != nil {
			tc.TimeoutRetries = *o.TimeoutRetries
		}
	}
	return tc
}

// EnabledForAny reports whether extraction is enabled globally or for any
// tenant override, so a caller can skip building the extractor (and its LLM
// client) when no tenant could use it.
func (c *LLMExtractionConfig) EnabledForAny() bool {
	if c.Enabled {
		return true
	}
	for _, o := range c.TenantOverrides {
		if o.Enabled != nil && *o.Enabled {
			return true
		}
	}
	return false
}

// llmExtractionIntField describes one integer setting: its key, what it
// does (for the error message), its inclusive range, and how to read it from
// the global config and from a tenant override. override is nil for a
// global-only setting.
type llmExtractionIntField struct {
	key      string
	purpose  string
	min, max int
	global   func(*LLMExtractionConfig) int
	override func(LLMExtractionOverride) *int
}

var llmExtractionIntFields = []llmExtractionIntField{
	{"chunk_chars", "how many characters of document text one LLM call receives (default 4000)", 1000, 100000,
		func(c *LLMExtractionConfig) int { return c.ChunkChars }, func(o LLMExtractionOverride) *int { return o.ChunkChars }},
	{"max_chunks", "the most LLM calls one import may need; a longer document is refused before any call (default 48)", 1, 200,
		func(c *LLMExtractionConfig) int { return c.MaxChunks }, func(o LLMExtractionOverride) *int { return o.MaxChunks }},
	{"max_controls_per_chunk", "the most controls one chunk's reply may hold (default 200)", 1, 1000,
		func(c *LLMExtractionConfig) int { return c.MaxControlsPerChunk }, func(o LLMExtractionOverride) *int { return o.MaxControlsPerChunk }},
	{"max_tokens", "the most tokens one reply may use (default 4096)", 256, 65536,
		func(c *LLMExtractionConfig) int { return c.MaxTokens }, func(o LLMExtractionOverride) *int { return o.MaxTokens }},
	{"max_stored", "the most extraction records one tenant keeps; past it the oldest is deleted, and importing its document again calls the LLM again (default 256)", 1, 100000,
		func(c *LLMExtractionConfig) int { return c.MaxStored }, func(o LLMExtractionOverride) *int { return o.MaxStored }},
	{"timeout_retries", "how many times a chunk's call that outlasted llm.timeout is sent again; each re-send may bill it again (default 0)", 0, 3,
		func(c *LLMExtractionConfig) int { return c.TimeoutRetries }, func(o LLMExtractionOverride) *int { return o.TimeoutRetries }},
	{"concurrency", "how many chunks are sent at once; global-only (default 1)", 1, 16,
		func(c *LLMExtractionConfig) int { return c.Concurrency }, nil},
}

const (
	llmExtractionModelPurpose = "it is the model alias that extracts controls, one the tenant's llm.allowed_models permits (default \"default\")"
	llmExtractionTempPurpose  = "it is the sampling temperature (default 0)"
)

// validateLLMExtraction checks the global settings and every tenant
// override. An override is checked only for the fields it sets, so a bad
// global value is reported once, not again for each tenant that inherits it.
func validateLLMExtraction(c *LLMExtractionConfig, tracker *sourceTracker) error {
	const prefix = "catalog.llm_extraction"
	var p problems
	addInt := func(path, purpose string, v, lo, hi int) {
		if v < lo || v > hi {
			p.add(path, "%s %d%s must be between %d and %d: it is %s: %w",
				path, v, formatSource(tracker, path), lo, hi, purpose, ErrInvalidConfig)
		}
	}
	addTemp := func(path string, v float64) {
		if math.IsNaN(v) || v < minLLMExtractionTemp || v > maxLLMExtractionTemp {
			p.add(path, "%s %g%s must be between %g and %g: %s: %w",
				path, v, formatSource(tracker, path), minLLMExtractionTemp, maxLLMExtractionTemp, llmExtractionTempPurpose, ErrInvalidConfig)
		}
	}
	addModel := func(path, v string) {
		if v == "" {
			p.add(path, "%s %q%s must not be empty: %s: %w", path, v, formatSource(tracker, path), llmExtractionModelPurpose, ErrInvalidConfig)
		}
	}

	addModel(prefix+".model", c.Model)
	for _, f := range llmExtractionIntFields {
		addInt(prefix+"."+f.key, f.purpose, f.global(c), f.min, f.max)
	}
	addTemp(prefix+".temperature", c.Temperature)
	if c.Timeout < minLLMExtractionTimeout || c.Timeout > maxLLMExtractionTimeout {
		path := prefix + ".timeout"
		p.add(path, "%s %s%s must be between %s and %s: it bounds one import's whole extraction; global-only (default 10m): %w",
			path, c.Timeout, formatSource(tracker, path), minLLMExtractionTimeout, maxLLMExtractionTimeout, ErrInvalidConfig)
	}

	for _, key := range slices.Sorted(maps.Keys(c.TenantOverrides)) {
		path := mapKeyPath(prefix+".tenant_overrides", key)
		if err := tenant.ValidateTenantID(key); err != nil {
			p.add(path, "%s key %q is not a valid tenant ID: it must be %s: %w",
				prefix+".tenant_overrides", key, tenant.IDRule, ErrInvalidConfig)
			continue
		}
		o := c.TenantOverrides[key]
		if o.Model != nil {
			addModel(path+".model", *o.Model)
		}
		for _, f := range llmExtractionIntFields {
			if f.override == nil {
				continue
			}
			if v := f.override(o); v != nil {
				addInt(path+"."+f.key, f.purpose, *v, f.min, f.max)
			}
		}
		if o.Temperature != nil {
			addTemp(path+".temperature", *o.Temperature)
		}
	}
	return p.err()
}
