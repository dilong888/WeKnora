package tools

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

type quoteGatewayKey struct{}
type quoteProof struct {
	Ref         string `json:"ref"`
	Version     string `json:"version"`
	Text        string `json:"text"`
	Origin      string `json:"origin"`
	Layer       string `json:"layer,omitempty"`
	ResolvedRef string `json:"resolved_ref,omitempty"`
}
type quoteGateway struct {
	db        *gorm.DB
	registry  *ToolRegistry
	sessionID string
	mu        sync.Mutex
	proofs    map[string]quoteProof
	snapshots map[string]bool
	receipts  map[string]bool
}

// Per-run state only. Session messages remain the durable source of quote references.
func (r *ToolRegistry) ConfigureQuoteGateway(db *gorm.DB, sessionID string) {
	if os.Getenv("QUOTE_CONTEXT_SECRET") == "" {
		return
	}
	r.quoteGateway = &quoteGateway{db: db, registry: r, sessionID: sessionID, proofs: map[string]quoteProof{}, snapshots: map[string]bool{}, receipts: map[string]bool{}}
}
func quoteHash(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func quoteProofFor(text, origin string) quoteProof {
	version := quoteHash([]byte(text))
	return quoteProof{Ref: "evidence:" + version, Version: version, Text: text, Origin: origin}
}
func quoteService(t *MCPTool) bool {
	return os.Getenv("QUOTE_SERVICE_NAME") != "" && t.service.Name == os.Getenv("QUOTE_SERVICE_NAME") &&
		os.Getenv("QUOTE_SERVICE_MCP_URL") != "" && t.service.URL != nil && *t.service.URL == os.Getenv("QUOTE_SERVICE_MCP_URL")
}
func (g *quoteGateway) remember(tool types.Tool, result *types.ToolResult, appendRef bool) {
	if result == nil || !result.Success {
		return
	}
	name, origin := tool.Name(), ""
	switch name {
	// v0.8.2 consolidated the retrieval tools (knowledge_search/grep_chunks ->
	// search_knowledge; list_knowledge_chunks/get_document_info ->
	// read_document) and keeps the old names only as allowlist aliases. Both
	// spellings must classify as knowledge evidence, or the quote answer gate
	// silently loses its knowledge provenance.
	case ToolSearchKnowledge, ToolReadDocument, ToolListDocuments,
		"knowledge_search", "grep_chunks", "list_knowledge_chunks", "get_document_info":
		origin = "knowledge"
	case ToolWebSearch, ToolWebFetch:
		origin = "external"
	}
	if t, ok := tool.(*MCPTool); ok {
		if quoteService(t) {
			if t.mcpTool.Name == "quote_analyze_attachment" && result.Data["quote_attachment_text"] == true {
				origin = "attachment"
			}
			if t.mcpTool.Name == "quote_review_source" {
				origin = "observation"
			}
			if t.mcpTool.Name == "quote_param_get" {
				origin = "registry"
			}
			var payload map[string]any
			text := result.Output
			if start := strings.Index(text, "{"); start >= 0 {
				_ = json.NewDecoder(strings.NewReader(text[start:])).Decode(&payload)
			}
			if nested, ok := payload["data"].(map[string]any); ok {
				payload = nested
			}
			if t.mcpTool.Name == "quote_model" || t.mcpTool.Name == "quote_analyze_attachment" || t.mcpTool.Name == "quote_read_result" {
				g.mu.Lock()
				if id, ok := payload["snapshot_id"].(string); ok && len(id) == 64 {
					g.snapshots[id] = true
				}
				for _, key := range []string{"receipt", "receipt_ref"} {
					if id, ok := payload[key].(string); ok && len(id) == 64 {
						g.receipts[id] = true
					}
				}
				g.mu.Unlock()
			}
		} else {
			origin = "external"
		}
	}
	if origin == "" {
		return
	}
	proof := quoteProofFor(result.Output, origin)
	if origin == "attachment" {
		if text, ok := result.Data["document_text"].(string); ok {
			proof = quoteProofFor(text, origin)
		}
	}
	// Prior platform-stamped evidence keeps its original identity after reload.
	if raw, ok := result.Data["quote_evidence"]; ok && !appendRef {
		b, _ := json.Marshal(raw)
		var previous quoteProof
		if json.Unmarshal(b, &previous) == nil && previous.Ref == "evidence:"+quoteHash([]byte(previous.Text)) {
			proof = previous
		}
	}
	g.mu.Lock()
	g.proofs[proof.Ref] = proof
	g.mu.Unlock()
	if appendRef {
		if result.Data == nil {
			result.Data = map[string]any{}
		}
		result.Data["quote_evidence"] = proof
		// Keep the citation identity visible even if the general output budget
		// truncates a long knowledge result later in the registry.
		result.Output = fmt.Sprintf("<quote_source ref=%q version=%q origin=%q />\n", proof.Ref, proof.Version, proof.Origin) + result.Output
	}
}
func quoteSorted(values map[string]bool) []string {
	out := make([]string, 0, len(values))
	for k := range values {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (g *quoteGateway) scope(ctx context.Context, t *MCPTool, input map[string]any) (map[string]any, error) {
	meta, ok := ToolExecFromContext(ctx)
	if !ok || meta.SessionID != g.sessionID || meta.UserID == "" {
		return nil, fmt.Errorf("quote session context missing")
	}
	principal, ok := types.PrincipalFromContext(ctx)
	if !ok || principal.StorageID() != meta.UserID {
		return nil, fmt.Errorf("quote principal mismatch")
	}
	var session types.Session
	if g.db == nil {
		return nil, fmt.Errorf("quote session storage unavailable")
	}
	if err := g.db.WithContext(ctx).Where("id = ?", g.sessionID).First(&session).Error; err != nil {
		return nil, fmt.Errorf("quote session unavailable")
	}
	if session.UserID != meta.UserID && !(principal.Type == types.PrincipalWebUser && session.UserID == principal.ID) {
		return nil, fmt.Errorf("quote session owner mismatch")
	}
	var docs []types.TemporaryDocument
	if err := g.db.WithContext(ctx).Where("tenant_id = ? AND session_id = ? AND expires_at > ?", session.TenantID, session.ID, time.Now()).Find(&docs).Error; err != nil {
		return nil, err
	}
	attachments := make([]string, 0, len(docs))
	for _, doc := range docs {
		if doc.Status == types.TemporaryDocumentStatusReady {
			attachments = append(attachments, doc.ID)
		}
	}
	var messages []types.Message
	if err := g.db.WithContext(ctx).Select("id", "role", "content", "agent_steps").Where("session_id = ?", session.ID).Find(&messages).Error; err != nil {
		return nil, err
	}
	for _, message := range messages {
		if message.Role == "user" {
			p := quoteProofFor(message.Content, "user")
			p.ResolvedRef = "message:" + message.ID
			g.mu.Lock()
			g.proofs[p.Ref] = p
			g.mu.Unlock()
		}
		// Old quote output references are accepted only from an enabled tool with the same identity.
		for _, step := range message.AgentSteps {
			for _, call := range step.ToolCalls {
				if prior, err := g.registry.GetTool(call.Name); err == nil {
					g.remember(prior, call.Result, false)
				}
			}
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	proofs := make([]quoteProof, 0)
	if calc, ok := input["calculation"].(map[string]any); ok {
		if plan, ok := calc["plan"].(map[string]any); ok {
			if sources, ok := plan["sources"].([]any); ok {
				for _, raw := range sources {
					source, ok := raw.(map[string]any)
					if !ok {
						continue
					}
					ref, _ := source["ref"].(string)
					layer, _ := source["layer"].(string)
					proof, exists := g.proofs[ref]
					if ref == "user:conversation" && layer == "user" {
						excerpt, _ := source["excerpt"].(string)
						for _, candidate := range g.proofs {
							if candidate.Origin == "user" && excerpt != "" && strings.Contains(candidate.Text, excerpt) {
								if !exists || candidate.ResolvedRef < proof.ResolvedRef {
									proof = candidate
									exists = true
								}
							}
						}
						if exists {
							proof.Ref = ref
							proof.Version = "current"
						}
					}
					if !exists {
						continue
					}
					allowed := proof.Origin == "user" && layer == "user" || proof.Origin == "external" && layer == "industry" ||
						(proof.Origin == "observation" || proof.Origin == "attachment") && (layer == "user" || layer == "observed") ||
						(proof.Origin == "knowledge" || proof.Origin == "registry") && (layer == "company" || layer == "industry" || layer == "theoretical" || layer == "observed")
					excerpt, _ := source["excerpt"].(string)
					if allowed {
						proof.Layer = layer
					}
					if excerpt != "" && strings.Contains(proof.Text, excerpt) {
						proof.Text = excerpt
					} else {
						proof.Text = ""
					}
					// Preserve ref/version for precise diagnostics; empty Layer/Text
					// still fails verification and never acquires source authority.
					proofs = append(proofs, proof)
				}
			}
		}
	}
	return map[string]any{"tenant": strconv.FormatUint(session.TenantID, 10), "user": meta.UserID, "session": session.ID, "tool": t.mcpTool.Name,
		"attachment_ids": attachments, "snapshot_ids": quoteSorted(g.snapshots), "receipt_refs": quoteSorted(g.receipts), "source_proofs": proofs}, nil
}
func quoteSignedHeader(secret, method, path string, body []byte) (string, error) {
	if len(secret) < 32 {
		return "", fmt.Errorf("quote context secret not configured")
	}
	claims, _ := json.Marshal(map[string]any{"method": method, "path": path, "digest": quoteHash(body), "expires": time.Now().Unix() + 120})
	encoded := base64.RawURLEncoding.EncodeToString(claims)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(encoded))
	return encoded + "." + hex.EncodeToString(mac.Sum(nil)), nil
}
func (g *quoteGateway) call(ctx context.Context, t *MCPTool, input map[string]any) (*types.ToolResult, error) {
	delete(input, "source_text") // Historical platform injection is not a model field or authority token.
	scope, err := g.scope(ctx, t, input)
	if err != nil {
		return nil, err
	}
	if t.mcpTool.Name == "quote_review_source" {
		return g.review(ctx, input, scope)
	}
	if t.mcpTool.Name == "quote_analyze_attachment" && input["view"] == "text" {
		return g.readAttachmentText(ctx, input, scope)
	}
	body, err := json.Marshal(map[string]any{"tool": t.mcpTool.Name, "arguments": input, "scope": scope})
	if err != nil {
		return nil, err
	}
	header, err := quoteSignedHeader(os.Getenv("QUOTE_CONTEXT_SECRET"), "POST", "/internal/quote", body)
	if err != nil {
		return nil, err
	}
	endpoint := os.Getenv("QUOTE_INTERNAL_URL")
	if endpoint == "" {
		return nil, fmt.Errorf("quote internal endpoint missing")
	}
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Quote-Context", header)
	response, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("quote service request failed")
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err = json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("invalid quote service response")
	}
	parts := []string{}
	for _, c := range result.Content {
		if c.Type == "text" {
			parts = append(parts, c.Text)
		}
	}
	text := strings.Join(parts, "\n")
	if response.StatusCode != 200 || result.IsError {
		return &types.ToolResult{Success: false, Error: text}, nil
	}
	return &types.ToolResult{Success: true, Output: text}, nil
}

// Read the saved document text, not the VLM summary or a guessed PDF page.
// The stored attachment and its original image references remain untouched.
func quoteAttachmentTextPage(content string, input map[string]any) (map[string]any, error) {
	text := content
	if strings.HasPrefix(text, "<quote_attachment ") {
		if end := strings.Index(text, "/>"); end >= 0 {
			text = strings.TrimLeft(text[end+2:], "\n")
		}
		if strings.HasPrefix(text, "[当前提取未识别出独立报价对象；") {
			if end := strings.Index(text, "\n\n"); end >= 0 {
				text = text[end+2:]
			}
		}
		if strings.HasPrefix(text, "<结构化图纸BOM>") {
			if end := strings.Index(text, "</结构化图纸BOM>"); end >= 0 {
				text = strings.TrimPrefix(text[end+len("</结构化图纸BOM>"):], "\n\n")
			}
		}
	}
	version := quoteHash([]byte(text))
	runes := []rune(text)
	offset := 0
	if value, exists := input["offset"]; exists {
		n, ok := value.(float64)
		if !ok || math.IsNaN(n) || n < 0 || n > float64(len(runes)) || n != math.Trunc(n) {
			return nil, fmt.Errorf("text offset outside source")
		}
		offset = int(n)
	}
	if expected, exists := input["text_version"]; exists && expected != version {
		return nil, fmt.Errorf("attachment text changed; restart text read")
	}
	if offset > 0 && input["text_version"] != version {
		return nil, fmt.Errorf("continued text read requires text_version")
	}
	query := ""
	if value, exists := input["query"]; exists {
		var ok bool
		query, ok = value.(string)
		if !ok || strings.TrimSpace(query) == "" || utf8.RuneCountInString(query) > 200 {
			return nil, fmt.Errorf("query must be 1..200 characters of literal text")
		}
	}
	page := map[string]any{"view": "text", "text_version": version, "total_characters": len(runes),
		"offset": offset, "next_offset": nil, "matched": true, "text": "",
		"source_kind": "saved_document_text", "physical_page_coverage": "unverified",
		"read_instruction": "原文可能有OCR/排版错误；文本位置不是PDF页码，图片可能是裁片。query按字面搜索，按next_offset/text_version续读；未命中不代表原附件无此内容。"}
	start := offset
	if query != "" {
		remaining := strings.ToLower(string(runes[offset:]))
		match := strings.Index(remaining, strings.ToLower(query))
		if match < 0 {
			page["matched"] = false
			return page, nil
		}
		start = max(offset, offset+utf8.RuneCountInString(remaining[:match])-200)
	}
	// At most 1800 runes: even JSON-escaped controls fit the tool budget.
	end := min(start+1800, len(runes))
	page["offset"], page["text"] = start, string(runes[start:end])
	if end < len(runes) {
		page["next_offset"] = end
	}
	return page, nil
}

func (g *quoteGateway) readAttachmentText(ctx context.Context, input, scope map[string]any) (*types.ToolResult, error) {
	for key := range input {
		if key != "attachment_id" && key != "view" && key != "query" && key != "offset" && key != "text_version" {
			return nil, fmt.Errorf("text view does not accept %s", key)
		}
	}
	id, ok := input["attachment_id"].(string)
	if !ok || id == "" {
		return nil, fmt.Errorf("text view requires one attachment_id")
	}
	var doc types.TemporaryDocument
	if err := g.db.WithContext(ctx).Where("id = ? AND session_id = ? AND tenant_id = ? AND expires_at > ? AND status = ?", id, g.sessionID, scope["tenant"], time.Now(), types.TemporaryDocumentStatusReady).First(&doc).Error; err != nil {
		return nil, fmt.Errorf("attachment text unavailable in this session")
	}
	page, err := quoteAttachmentTextPage(doc.Content, input)
	if err != nil {
		return nil, err
	}
	page["attachment_id"], page["file_name"] = doc.ID, doc.FileName
	raw, err := json.Marshal(page)
	if err != nil {
		return nil, err
	}
	return &types.ToolResult{Success: true, Output: string(raw), Data: map[string]any{"quote_attachment_text": true, "document_text": page["text"]}}, nil
}

func (g *quoteGateway) review(ctx context.Context, input, scope map[string]any) (*types.ToolResult, error) {
	if len(input) != 3 {
		return nil, fmt.Errorf("review only accepts attachment_id,image_refs,question")
	}
	id, _ := input["attachment_id"].(string)
	question, _ := input["question"].(string)
	refs, ok := input["image_refs"].([]any)
	if id == "" || strings.TrimSpace(question) == "" || len([]rune(question)) > 4000 || !ok || len(refs) < 1 || len(refs) > 4 {
		return nil, fmt.Errorf("invalid focused review inputs")
	}
	var doc types.TemporaryDocument
	if err := g.db.WithContext(ctx).Where("id = ? AND session_id = ? AND tenant_id = ? AND expires_at > ? AND status = ?", id, g.sessionID, scope["tenant"], time.Now(), types.TemporaryDocumentStatusReady).First(&doc).Error; err != nil {
		return nil, fmt.Errorf("review attachment unavailable in this session")
	}
	var stored []types.TemporaryDocumentImage
	if json.Unmarshal(doc.ImageRefs, &stored) != nil {
		return nil, fmt.Errorf("invalid attachment image manifest")
	}
	images := []map[string]string{}
	seen := map[string]bool{}
	for _, value := range refs {
		ref, ok := value.(string)
		if !ok || ref == "" || seen[ref] {
			return nil, fmt.Errorf("invalid or duplicate review reference")
		}
		seen[ref] = true
		var matched *types.TemporaryDocumentImage
		for i := range stored {
			if stored[i].OriginalRef == ref || stored[i].URL == ref {
				if matched != nil {
					return nil, fmt.Errorf("ambiguous image reference")
				}
				matched = &stored[i]
			}
		}
		if matched == nil || api.LocalImageResolver == nil {
			return nil, fmt.Errorf("image reference not in current attachment")
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		raw, ok := api.LocalImageResolver(matched.URL)
		if !ok || len(raw) == 0 || len(raw) > 10<<20 {
			return nil, fmt.Errorf("authorized image unavailable or exceeds 10MiB")
		}
		images = append(images, map[string]string{"ref": ref, "data_b64": base64.StdEncoding.EncodeToString(raw)})
	}
	body, _ := json.Marshal(map[string]any{"images": images, "question": question})
	header, err := quoteSignedHeader(os.Getenv("QUOTE_CONTEXT_SECRET"), "POST", "/review", body)
	if err != nil {
		return nil, err
	}
	endpoint := os.Getenv("QUOTE_VISION_URL")
	if endpoint == "" {
		endpoint = "http://quote-vision:8794/extract"
	}
	endpoint = strings.TrimSuffix(endpoint, "/extract") + "/review"
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Quote-Context", header)
	response, err := (&http.Client{Timeout: 55 * time.Second}).Do(req)
	if err != nil {
		return &types.ToolResult{Success: false, Error: "图片复核未完成（超时/取消或服务失败），原附件状态不变；远端计算可能短暂继续。"}, nil
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 12001))
	if err != nil || len(raw) > 12000 {
		return nil, fmt.Errorf("review output invalid or exceeds budget")
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if response.StatusCode != 200 {
		return &types.ToolResult{Success: false, Error: string(raw)}, nil
	}
	return &types.ToolResult{Success: true, Output: string(raw)}, nil
}
