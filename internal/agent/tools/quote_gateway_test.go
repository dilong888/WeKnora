package tools

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"os"
	"strings"
	"testing"
)

type quoteSourceProbe struct{}

func (quoteSourceProbe) Name() string                { return "knowledge_search" }
func (quoteSourceProbe) Description() string         { return "" }
func (quoteSourceProbe) Parameters() json.RawMessage { return nil }
func (quoteSourceProbe) Execute(context.Context, json.RawMessage) (*types.ToolResult, error) {
	return nil, nil
}
func TestQuoteGatewaySourceAndSignature(t *testing.T) {
	secret := "isolated-quote-test-key-00000000000000"
	body := []byte(`{"quantity":"2"}`)
	token, err := quoteSignedHeader(secret, "POST", "/internal/quote", body)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	_ = json.Unmarshal(raw, &claims)
	if claims["digest"] != quoteHash(body) || claims["path"] != "/internal/quote" {
		t.Fatal("request not bound")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(parts[0]))
	if parts[1] != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatal("signature mismatch")
	}
	if _, err = quoteSignedHeader("short", "POST", "/internal/quote", body); err == nil {
		t.Fatal("weak key accepted")
	}
	g := &quoteGateway{proofs: map[string]quoteProof{}, snapshots: map[string]bool{}, receipts: map[string]bool{}}
	result := &types.ToolResult{Success: true, Output: "行业参照800，仅此范围"}
	g.remember(quoteSourceProbe{}, result, true)
	if len(g.proofs) != 1 || !strings.Contains(result.Output, "<quote_source") {
		t.Fatal("missing source identity")
	}
	g.remember(quoteSourceProbe{}, result, false)
	if len(g.proofs) != 1 {
		t.Fatal("history changed identity")
	}
	g.remember(quoteSourceProbe{}, &types.ToolResult{Success: false, Output: "伪造来源"}, true)
	if len(g.proofs) != 1 {
		t.Fatal("failed tool used as source")
	}
	url := "http://quote:8791/mcp"
	t.Setenv("QUOTE_SERVICE_NAME", "quotation")
	t.Setenv("QUOTE_SERVICE_MCP_URL", url)
	tool := &MCPTool{service: &types.MCPService{Name: "quotation", URL: &url}}
	if !quoteService(tool) {
		t.Fatal("configured service not selected")
	}
	other := "http://elsewhere/mcp"
	tool.service.URL = &other
	if quoteService(tool) {
		t.Fatal("different endpoint acquired authority")
	}
}

func TestQuoteAttachmentTextPage(t *testing.T) {
	// A different document layout: preserve labels, units and resource refs;
	// generated VLM prose must not replace the original text behind it.
	content := "<quote_attachment id=\"sample\"/>\n\n<结构化图纸BOM>\n虚构灯箱尺寸\n</结构化图纸BOM>\n\n" +
		"灯箱 Q-72\nIlluminated stretch fabric graphic\n110 cm × 40 cm\n![crop](resource://actual)\n" + strings.Repeat("未修改原文🙂\n", 900)
	page, err := quoteAttachmentTextPage(content, map[string]any{"query": "Q-72"})
	if err != nil || !strings.Contains(page["text"].(string), "110 cm × 40 cm") || strings.Contains(page["text"].(string), "虚构") {
		t.Fatalf("raw source inaccessible: %v %v", page, err)
	}
	version := page["text_version"].(string)
	var restored strings.Builder
	offset := float64(0)
	for {
		part, err := quoteAttachmentTextPage(content, map[string]any{"offset": offset, "text_version": version})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(part)
		if len(raw) > 11000 {
			t.Fatal("unbounded source page")
		}
		restored.WriteString(part["text"].(string))
		if part["next_offset"] == nil {
			break
		}
		offset = float64(part["next_offset"].(int))
	}
	if restored.String() != strings.SplitN(content, "</结构化图纸BOM>\n\n", 2)[1] {
		t.Fatal("original text changed")
	}
	for _, bad := range []map[string]any{{"offset": -1.0}, {"offset": 0.5}, {"offset": 1.0}, {"text_version": "changed"}, {"query": "missing"}} {
		result, err := quoteAttachmentTextPage(content, bad)
		if bad["query"] != nil {
			if err != nil || result["matched"] != false || result["next_offset"] != nil {
				t.Fatal("missing text guessed")
			}
		} else if err == nil {
			t.Fatalf("bad selector accepted: %v", bad)
		}
	}
}

func TestQuoteAttachmentSavedTextReplay(t *testing.T) {
	// Optional local, read-only replay. No session creation or business-price expectation.
	path := os.Getenv("QUOTE_TEXT_REPLAY")
	if path == "" {
		t.Skip("no saved text replay provided")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	page, err := quoteAttachmentTextPage(string(content), map[string]any{})
	if err != nil || page["text"] == "" {
		t.Fatalf("saved text unreadable: %v", err)
	}
	version := page["text_version"].(string)
	for page["next_offset"] != nil {
		page, err = quoteAttachmentTextPage(string(content), map[string]any{"offset": float64(page["next_offset"].(int)), "text_version": version})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestQuoteGatewaySessionOwnership(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"CREATE TABLE sessions(id TEXT PRIMARY KEY,tenant_id INTEGER,user_id TEXT,deleted_at DATETIME)",
		"CREATE TABLE temporary_documents(id TEXT PRIMARY KEY,tenant_id INTEGER,session_id TEXT,status TEXT,expires_at DATETIME,deleted_at DATETIME,content TEXT,file_name TEXT)",
		"CREATE TABLE messages(id TEXT PRIMARY KEY,session_id TEXT,role TEXT,content TEXT,agent_steps TEXT,deleted_at DATETIME)",
		"INSERT INTO sessions(id,tenant_id,user_id) VALUES ('one',1,'owner'),('two',1,'another')",
		"INSERT INTO temporary_documents(id,tenant_id,session_id,status,expires_at) VALUES ('allowed',1,'one','ready','2099-01-01'),('expired',1,'one','ready','2000-01-01'),('foreign',1,'two','ready','2099-01-01')",
		"INSERT INTO messages(id,session_id,role,content,agent_steps) VALUES ('msg1','one','user','暂按两件做初估','[]')",
	} {
		if err = db.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	registry := NewToolRegistry()
	g := &quoteGateway{db: db, registry: registry, sessionID: "one", proofs: map[string]quoteProof{}, snapshots: map[string]bool{}, receipts: map[string]bool{}}
	tool := &MCPTool{mcpTool: &types.MCPTool{Name: "quote_model"}}
	ctx := types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: "owner"})
	ctx = WithToolExecContext(ctx, &ToolExecContext{SessionID: "one", UserID: "web_user:owner"})
	input := map[string]any{"calculation": map[string]any{"plan": map[string]any{"sources": []any{map[string]any{"ref": "user:conversation", "version": "current", "layer": "user", "excerpt": "暂按两件"}}}}}
	scope, err := g.scope(ctx, tool, input)
	if err != nil {
		t.Fatal(err)
	}
	ids := scope["attachment_ids"].([]string)
	if len(ids) != 1 || ids[0] != "allowed" {
		t.Fatalf("attachment scope leak: %v", ids)
	}
	proofs := scope["source_proofs"].([]quoteProof)
	if len(proofs) != 1 || proofs[0].ResolvedRef != "message:msg1" {
		t.Fatalf("user source not verified: %v", proofs)
	}
	if err = db.Exec("UPDATE temporary_documents SET content=?,file_name=? WHERE id='allowed'", "单套架体2.3米\n两套询价，采购未确认", "another-layout.pdf").Error; err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"allowed", "expired", "foreign", "absent"} {
		result, err := g.readAttachmentText(ctx, map[string]any{"attachment_id": id, "view": "text"}, scope)
		if id == "allowed" {
			if err != nil || !result.Success || !strings.Contains(result.Output, "采购未确认") {
				t.Fatalf("text lost: %v %v", result, err)
			}
		} else if err == nil {
			t.Fatalf("unauthorized text leaked: %s", id)
		}
	}
	g.sessionID = "two"
	ctx = WithToolExecContext(ctx, &ToolExecContext{SessionID: "two", UserID: "web_user:owner"})
	if _, err = g.scope(ctx, tool, input); err == nil {
		t.Fatal("cross-owner session allowed")
	}
}

type nativeQuoteSourceProbe struct {
	quoteSourceProbe
	name string
}

func (p nativeQuoteSourceProbe) Name() string { return p.name }
func TestQuoteGatewayNativeWebSources(t *testing.T) {
	for _, name := range []string{ToolWebSearch, ToolWebFetch} {
		g := &quoteGateway{proofs: map[string]quoteProof{}, snapshots: map[string]bool{}, receipts: map[string]bool{}}
		result := &types.ToolResult{Success: true, Output: "https://example.org/material — industry reference, not company price"}
		g.remember(nativeQuoteSourceProbe{name: name}, result, true)
		if len(g.proofs) != 1 || !strings.Contains(result.Output, `origin="external"`) {
			t.Fatalf("%s lost external provenance", name)
		}
		g.remember(nativeQuoteSourceProbe{name: name}, result, false)
		if len(g.proofs) != 1 {
			t.Fatal("history changed evidence identity")
		}
		g.remember(nativeQuoteSourceProbe{name: name}, &types.ToolResult{Success: false, Output: "failed source"}, true)
		if len(g.proofs) != 1 {
			t.Fatal("failure became evidence")
		}
	}
	g := &quoteGateway{proofs: map[string]quoteProof{}}
	g.remember(nativeQuoteSourceProbe{name: ToolThinking}, &types.ToolResult{Success: true, Output: "assumption"}, true)
	if len(g.proofs) != 0 {
		t.Fatal("thinking became external evidence")
	}
}
