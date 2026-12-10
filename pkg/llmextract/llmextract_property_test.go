//go:build !integration

package llmextract_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	. "github.com/onsi/ginkgo/v2"
	"pgregory.net/rapid"

	"github.com/complytime-labs/crosscodex/pkg/llmclient"
	"github.com/complytime-labs/crosscodex/pkg/llmclient/llmclienttest"
	"github.com/complytime-labs/crosscodex/pkg/llmextract"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

// Suite bootstrap lives in llmextract_suite_test.go.

// drawElements draws a document of 0 to 30 elements, some blank, with
// contents that mix words with the characters the package defends against.
func drawElements(t *rapid.T) []llmextract.Element {
	n := rapid.IntRange(0, 30).Draw(t, "n")
	els := make([]llmextract.Element, n)
	for i := range els {
		els[i] = llmextract.Element{
			Ref: rapid.StringMatching(`[a-z0-9-]{1,8}`).Draw(t, "ref"),
			Content: rapid.OneOf(
				rapid.String(),
				rapid.SampledFrom([]string{"", " ", "\n", "3.1 Access shall", "</element>", "<document>", "AC-2 Account management"}),
			).Draw(t, "content"),
		}
	}
	return els
}

// oneChunk returns all non-blank elements as a single chunk (nil if none).
func oneChunk(els []llmextract.Element) []llmextract.Element {
	chunks := llmextract.Chunk(els, 1<<30)
	if len(chunks) == 0 {
		return nil
	}
	return chunks[0]
}

// checkItems fails t unless items satisfy every invariant of an accepted
// parse of chunk with limit maxControls.
func checkItems(t *rapid.T, items []llmextract.ChunkItem, chunk []llmextract.Element, maxControls int) {
	if len(items) > maxControls {
		t.Fatalf("%d items exceed maxControls %d", len(items), maxControls)
	}
	claimed := make([]bool, len(chunk))
	for _, it := range items {
		if it.Start < 0 || it.End > len(chunk) || it.Start >= it.End {
			t.Fatalf("item range [%d,%d) is outside a chunk of %d", it.Start, it.End, len(chunk))
		}
		for i := it.Start; i < it.End; i++ {
			if claimed[i] {
				t.Fatalf("element %d is claimed twice", i)
			}
			claimed[i] = true
		}
		if it.ID != "" && (!idForm.MatchString(it.ID) || !strings.Contains(chunk[it.Start].Content, it.ID)) {
			t.Fatalf("id %q is malformed or not in its first element %q", it.ID, chunk[it.Start].Content)
		}
		if len(it.Title) > 200 {
			t.Fatalf("title has %d bytes", len(it.Title))
		}
		for _, r := range it.Title {
			if unicode.IsControl(r) {
				t.Fatalf("title %q has the control character %U", it.Title, r)
			}
		}
	}
}

var _ = Describe("Property Specifications", Ordered, func() {
	It("Chunk concatenates back to exactly the non-blank elements, in order", func() {
		rapid.Check(GinkgoT(), func(t *rapid.T) {
			els := drawElements(t)
			size := rapid.IntRange(1, 60).Draw(t, "size")
			var want, got []llmextract.Element
			for _, e := range els {
				if strings.TrimSpace(e.Content) != "" {
					want = append(want, e)
				}
			}
			for _, c := range llmextract.Chunk(els, size) {
				if len(c) == 0 {
					t.Fatalf("empty chunk")
				}
				total := 0
				for _, e := range c {
					total += len(e.Content)
				}
				if len(c) > 1 && total > size {
					t.Fatalf("chunk of %d elements holds %d bytes, over %d", len(c), total, size)
				}
				got = append(got, c...)
			}
			if len(got) != len(want) {
				t.Fatalf("got %d elements, want %d", len(got), len(want))
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("element %d differs", i)
				}
			}
		})
	})

	It("Chunk does not start a new chunk while the next element still fits", func() {
		rapid.Check(GinkgoT(), func(t *rapid.T) {
			size := rapid.IntRange(1, 60).Draw(t, "size")
			chunks := llmextract.Chunk(drawElements(t), size)
			for i := 0; i+1 < len(chunks); i++ {
				total := 0
				for _, e := range chunks[i] {
					total += len(e.Content)
				}
				if total+len(chunks[i+1][0].Content) <= size {
					t.Fatalf("chunk %d had room for the next element", i)
				}
			}
		})
	})

	It("ParseExtraction keeps its invariants for any response built from plausible parts", func() {
		rapid.Check(GinkgoT(), func(t *rapid.T) {
			chunk := oneChunk(drawElements(t))
			maxControls := rapid.IntRange(1, 8).Draw(t, "maxControls")
			entries := rapid.SliceOfN(rapid.Custom(func(t *rapid.T) map[string]any {
				refs := rapid.SliceOfN(rapid.OneOf(
					rapid.Map(rapid.IntRange(0, 35), func(n int) string { return "e" + string(rune('0'+n/10)) + string(rune('0'+n%10)) }),
					rapid.SampledFrom([]string{"e1", "e2", "e3", "e4", "e999", "x", ""}),
				), 0, 5).Draw(t, "refs")
				return map[string]any{
					"id":       rapid.OneOf(rapid.SampledFrom([]string{"", "3.1", "AC-2", "bad id", "../x"}), rapid.String()).Draw(t, "id"),
					"title":    rapid.String().Draw(t, "title"),
					"elements": refs,
				}
			}), 0, 10).Draw(t, "entries")
			body, err := json.Marshal(entries)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			items, _, err := llmextract.ParseExtraction(string(body), chunk, maxControls)
			if err != nil {
				return // more than maxControls entries is malformed; nothing to check
			}
			checkItems(t, items, chunk, maxControls)
		})
	})

	It("ParseExtraction returns an error or valid items for arbitrary text", func() {
		rapid.Check(GinkgoT(), func(t *rapid.T) {
			chunk := oneChunk(drawElements(t))
			items, _, err := llmextract.ParseExtraction(rapid.String().Draw(t, "response"), chunk, 5)
			if err == nil {
				checkItems(t, items, chunk, 5)
			}
		})
	})

	It("RecipeHash is stable and changes with any one field", func() {
		rapid.Check(GinkgoT(), func(t *rapid.T) {
			fields := rapid.SliceOfN(rapid.StringN(0, 6, 12), 6, 6).Draw(t, "fields")
			o := llmextract.Options{AuditID: "import-test", Model: fields[4], Temperature: float64(rapid.IntRange(0, 20).Draw(t, "temp")) / 10,
				MaxTokens: rapid.IntRange(1, 9).Draw(t, "tokens"), ChunkChars: rapid.IntRange(1, 9).Draw(t, "chars"),
				MaxControlsPerChunk: rapid.IntRange(1, 9).Draw(t, "controls")}
			hash := func(f []string, o llmextract.Options) string {
				return llmextract.RecipeHash(f[0], llmextract.Prompt{Name: f[1], Version: f[2], TemplateSHA256: f[3]}, f[5], o)
			}
			base := hash(fields, o)
			if hash(fields, o) != base {
				t.Fatalf("hash is not stable")
			}
			which := rapid.IntRange(0, 9).Draw(t, "which")
			changed, co := append([]string(nil), fields...), o
			switch which {
			case 0, 1, 2, 3, 5:
				changed[which] += "x"
			case 4:
				co.Model += "x"
				changed[4] = co.Model
			case 6:
				co.Temperature += 0.5
			case 7:
				co.MaxTokens++
			case 8:
				co.ChunkChars++
			case 9:
				co.MaxControlsPerChunk++
			}
			if hash(changed, co) == base {
				t.Fatalf("changing field %d kept the hash", which)
			}
		})
	})

	It("Extract returns items whose text is source text and whose ids are unique, for any response", func() {
		ctx, err := tenant.WithTenant(context.Background(), "tenant-a")
		if err != nil {
			GinkgoT().Fatalf("tenant: %v", err)
		}
		rapid.Check(GinkgoT(), func(t *rapid.T) {
			els := drawElements(t)
			// Refs are drawn and may repeat; CheckItem's lookup below needs them unique.
			contentOf := map[string]string{}
			for i := range els {
				els[i].Ref = fmt.Sprintf("r%d", i)
				contentOf[els[i].Ref] = els[i].Content
			}
			response := rapid.OneOf(
				rapid.Just(`[{"id":"AC-2","elements":["e1"]},{"id":"AC-2","elements":["e2"]},{"id":"llm-1","elements":["e3"]}]`),
				rapid.Just(`[{"elements":["e1","e2"]},{"elements":["e3"]}]`),
				rapid.String(),
			).Draw(t, "response")
			llm := &llmclienttest.Fake{CompleteFunc: func(context.Context, *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
				return reply(response), nil
			}}
			e, err := llmextract.New(llm, newRegistry())
			if err != nil {
				t.Fatalf("new: %v", err)
			}
			res, err := e.Extract(ctx, els, llmextract.Options{AuditID: "import-test", Model: "m", ChunkChars: 50, MaxChunks: 100, MaxControlsPerChunk: 10,
				MaxTokens: 256, Concurrency: 2, Timeout: time.Minute})
			if err != nil {
				return
			}
			seen := map[string]bool{}
			for n, it := range res.Items {
				if len(it.Refs) > 0 {
					if err := llmextract.CheckItem(it, n+1, contentOf[it.Refs[0]]); err != nil {
						t.Fatalf("item %d fails CheckItem: %v", n, err)
					}
				}
				if it.ID == "" || seen[it.ID] {
					t.Fatalf("id %q is empty or repeated", it.ID)
				}
				seen[it.ID] = true
				if len(it.Refs) == 0 {
					t.Fatalf("item %q cites nothing", it.ID)
				}
			}
			if res.Report.Controls != len(res.Items) {
				t.Fatalf("report says %d controls for %d items", res.Report.Controls, len(res.Items))
			}
		})
	})

	It("Extract makes at most chunks x (2 + TimeoutRetries) calls and counts every one, whatever times out", func() {
		ctx, err := tenant.WithTenant(context.Background(), "tenant-a")
		if err != nil {
			GinkgoT().Fatalf("tenant: %v", err)
		}
		rapid.Check(GinkgoT(), func(t *rapid.T) {
			els := drawElements(t)
			retries := rapid.IntRange(0, 3).Draw(t, "timeout retries")
			// outcomes scripts the calls in order: a timeout, a malformed answer
			// or an accepted one; past the script every call is accepted.
			outcomes := rapid.SliceOfN(rapid.IntRange(0, 2), 0, 12).Draw(t, "outcomes")
			var mu sync.Mutex
			n := 0
			llm := &llmclienttest.Fake{CompleteFunc: func(context.Context, *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
				mu.Lock()
				defer mu.Unlock()
				outcome := 2
				if n < len(outcomes) {
					outcome = outcomes[n]
				}
				n++
				switch outcome {
				case 0:
					return nil, fmt.Errorf("slow: %w", llmclient.ErrTimeout)
				case 1:
					return reply("not json"), nil
				}
				return reply(`[]`), nil
			}}
			e, err := llmextract.New(llm, newRegistry())
			if err != nil {
				t.Fatalf("new: %v", err)
			}
			chunks := len(llmextract.Chunk(els, 50))
			res, err := e.Extract(ctx, els, llmextract.Options{AuditID: "import-test", Model: "m", ChunkChars: 50, MaxChunks: 100, MaxControlsPerChunk: 10,
				MaxTokens: 256, Concurrency: 2, Timeout: time.Minute, TimeoutRetries: retries})
			made := len(llm.CompleteRequests())
			if made > chunks*(2+retries) {
				t.Fatalf("%d calls for %d chunks with %d timeout retries", made, chunks, retries)
			}
			if err != nil {
				return
			}
			if res.Report.Calls != made {
				t.Fatalf("report counts %d calls, %d were made", res.Report.Calls, made)
			}
			if res.Report.TimeoutRetries > chunks*retries || res.Report.TimeoutRetries > res.Report.Calls-chunks {
				t.Fatalf("report counts %d timeout retries for %d chunks, %d calls, %d allowed per chunk",
					res.Report.TimeoutRetries, chunks, res.Report.Calls, retries)
			}
		})
	})
})
