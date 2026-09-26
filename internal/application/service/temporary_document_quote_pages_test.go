package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/Tencent/WeKnora/internal/models/api"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/infrastructure/chunker"
	"github.com/Tencent/WeKnora/internal/types"
)

func TestQuotePromptDoesNotExposeChunkCountsAsDocumentFacts(t *testing.T) {
	options := types.JSON([]byte(`{"quote_snapshot":true}`))
	selected, total := temporaryDocumentPromptChunkCounts(options, 4, 55)
	if selected != 0 || total != 0 {
		t.Fatal("quote prompt must not expose retrieval chunk counts as source facts")
	}
	selected, total = temporaryDocumentPromptChunkCounts(nil, 4, 55)
	if selected != 4 || total != 55 {
		t.Fatal("ordinary document behavior changed")
	}
}

func TestTextOnlyQuoteDocumentRecordsEvidenceOnly(t *testing.T) {
	var marked bool
	extract := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"facts":{"items":[],"source_manifest":{"extraction":{"image_observations":[{"source_image_index":0}]}}},"bom":"","pages":[],"errors":0}`))
	}))
	defer extract.Close()
	materialize := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		facts, ok := body["facts"].(map[string]any)
		marked = ok && facts["source_manifest"] != nil && body["attachment_id"] == "text-layout"
		w.WriteHeader(http.StatusOK)
	}))
	defer materialize.Close()
	t.Setenv("QUOTE_VISION_URL", extract.URL)
	t.Setenv("QUOTE_MATERIALIZE_URL", materialize.URL)
	t.Setenv("QUOTE_MATERIALIZE_TOKEN", "test-only")
	s := &temporaryDocumentService{}
	content, err := s.materializeQuoteSnapshot(context.Background(), "text-layout", nil, "Layout plan without individual products")
	if err != nil || !marked || !strings.Contains(content, "Layout plan") ||
		!strings.Contains(content, `<quote_attachment id="text-layout"/>`) ||
		!strings.Contains(content, "不能据此断言") {
		t.Fatalf("valid design evidence must have a terminal alias: marked=%v err=%v content=%s", marked, err, content)
	}
}

func TestCollectQuotePageImageBytesUsesMarkdownReferencedPagesOnly(t *testing.T) {
	refs := []types.ImageRef{
		{OriginalRef: "resource://page-a", ImageData: []byte("page-a")},
		{OriginalRef: "resource://internal-preview", ImageData: []byte("internal")},
		{OriginalRef: "resource://page-b", ImageData: []byte("page-b")},
		{OriginalRef: "resource://thumbnail", ImageData: []byte("thumbnail")},
	}
	markdown := "![A](resource://page-a)\n![B](resource://page-b)\n![A again](resource://page-a)"

	got, err := collectQuotePageImageBytes(markdown, refs)
	if err != nil {
		t.Fatalf("collectQuotePageImageBytes returned error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected exactly 2 markdown-referenced pages, got %d", len(got))
	}
	if !bytes.Equal(got[0], []byte("page-a")) || !bytes.Equal(got[1], []byte("page-b")) {
		t.Fatalf("expected markdown order page-a/page-b, got %q/%q", got[0], got[1])
	}
}

func TestCollectQuotePageImageBytesFailsWhenAReferencedPageHasNoBytes(t *testing.T) {
	refs := []types.ImageRef{{OriginalRef: "resource://page-a", ImageData: []byte("page-a")}}

	_, err := collectQuotePageImageBytes("![A](resource://page-a)\n![B](resource://page-b)", refs)
	if err == nil || !strings.Contains(err.Error(), "resource://page-b") {
		t.Fatalf("expected missing referenced page to fail with its reference, got %v", err)
	}
}

func TestTemporaryDocumentContentRespectsBudget(t *testing.T) {
	for _, withChunks := range []bool{false, true} {
		text := strings.Repeat("尺寸待确认 mixed text ", 2000)
		doc := &types.TemporaryDocument{Content: text, TokenCount: 0}
		if withChunks {
			chunks, _ := json.Marshal([]types.TemporaryDocumentChunk{{Seq: 1, Content: text, TokenCount: 1}})
			doc.Chunks = types.JSON(chunks)
		}
		got, selected, total := selectTemporaryDocumentContentWithBudget(doc, "", 100)
		if count := chunker.ApproxTokenCount(got, chunker.DetectLanguage(got)); count > 100 || got == "" {
			t.Fatalf("chunks=%v budget overflow or empty: %d", withChunks, count)
		}
		if selected == total {
			t.Fatal("truncated content must not be reported as full")
		}
	}
	doc := &types.TemporaryDocument{Content: "a"}
	got, _, _ := selectTemporaryDocumentContentWithBudget(doc, "", 0)
	if got != "" {
		t.Fatal("zero budget must not restore full budget")
	}
}

func TestTemporaryDocumentPromptBudgetsWithoutTables(t *testing.T) {
	documents := []*types.TemporaryDocument{
		{ID: "drawing-one", FileType: ".pdf"},
		{ID: "drawing-two", FileType: ".dxf"},
	}
	budgets := temporaryDocumentPromptBudgets(documents)
	for _, document := range documents {
		if budgets[document.ID] != temporaryDocumentPromptBudget/len(documents) {
			t.Fatalf("non-table document lost budget: %v", budgets)
		}
	}
}

func TestTemporaryDocumentPromptBudgetsOnlyTablesAndEmpty(t *testing.T) {
	if len(temporaryDocumentPromptBudgets(nil)) != 0 {
		t.Fatal("empty input must have empty budgets")
	}
	documents := []*types.TemporaryDocument{{ID: "a", FileType: ".csv"}, {ID: "b", FileType: ".xls"}}
	budgets := temporaryDocumentPromptBudgets(documents)
	if budgets["a"]+budgets["b"] != temporaryDocumentPromptBudget {
		t.Fatalf("table-only pool lost budget: %v", budgets)
	}
}

func TestTemporaryDocumentPromptBudgetsPrioritizeStructuredTables(t *testing.T) {
	documents := []*types.TemporaryDocument{
		{ID: "table", FileType: ".xlsx"},
		{ID: "drawing", FileType: ".pdf"},
		{ID: "image", FileType: ".png"},
	}
	budgets := temporaryDocumentPromptBudgets(documents)
	if budgets["table"] != temporaryDocumentPromptBudget*3/5 {
		t.Fatalf("table budget=%d", budgets["table"])
	}
	if budgets["drawing"] != temporaryDocumentPromptBudget/5 || budgets["image"] != temporaryDocumentPromptBudget/5 {
		t.Fatalf("non-table budgets=%d/%d", budgets["drawing"], budgets["image"])
	}
	if isStructuredQuoteTable(".pdf") || !isStructuredQuoteTable(".csv") {
		t.Fatal("structured table classification mismatch")
	}
}

func TestCollectQuotePageResourcesBoundedConcurrentAndOrdered(t *testing.T) {
	old := api.LocalImageResolver
	defer func() { api.LocalImageResolver = old }()
	var mu sync.Mutex
	active, peak, calls := 0, 0, 0
	gate := make(chan struct{})
	started := make(chan struct{}, 64)
	api.LocalImageResolver = func(ref string) ([]byte, bool) {
		mu.Lock()
		active++
		calls++
		if active > peak {
			peak = active
		}
		mu.Unlock()
		started <- struct{}{}
		<-gate
		time.Sleep(time.Millisecond)
		mu.Lock()
		active--
		mu.Unlock()
		return []byte(ref), true
	}
	refs := make([]types.ImageRef, 24)
	md := ""
	for i := range refs {
		ref := fmt.Sprintf("resource://unseen-%02d", i)
		refs[i] = types.ImageRef{OriginalRef: ref}
		md += "![x](" + ref + ")\n"
	}
	done := make(chan error, 2)
	for run := 0; run < 2; run++ {
		go func() {
			pages, err := collectQuotePageImageBytes(md, refs)
			if err == nil {
				for i, ref := range refs {
					if i >= len(pages) || string(pages[i]) != ref.OriginalRef {
						err = fmt.Errorf("source order/coverage changed at %d", i)
						break
					}
				}
			}
			done <- err
		}()
	}
	concurrent := true
	// More than two starts proves reads within each document are concurrent.
	for n := 0; n < 3; n++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			concurrent = false
		}
	}
	close(gate)
	for run := 0; run < 2; run++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if !concurrent || peak <= 2 || peak > 8 || calls != 48 {
		t.Fatalf("read concurrency/coverage failed: concurrent=%v peak=%d calls=%d", concurrent, peak, calls)
	}
	api.LocalImageResolver = func(ref string) ([]byte, bool) {
		if ref == refs[7].OriginalRef {
			return nil, false
		}
		return []byte(ref), true
	}
	if pages, err := collectQuotePageImageBytes(md, refs); err == nil || pages != nil || !strings.Contains(err.Error(), refs[7].OriginalRef) {
		t.Fatalf("missing bytes must fail without partial success: %v", err)
	}
}
