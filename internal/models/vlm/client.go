package vlm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

// ExtractResult 是 quote-vision /extract 的转发结果：bom 为人类可读结构化文本
// （旧中转，保留作款名/序号回读与兜底）；Facts 为 facts 契约 JSON（主产物，
// string 化后直通引擎，中间不做 <结构化图纸BOM> 文本降级）。
type ExtractResult struct {
	Bom   string
	Facts string
}

// FactItemCount validates the quote-vision facts envelope and reports its
// extracted object count. Empty observations remain materializable evidence.
func FactItemCount(raw string) (int, error) {
	var payload struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return 0, fmt.Errorf("invalid facts: %w", err)
	}
	return len(payload.Items), nil
}

// FactsBlock 返回用于注入 Agent 全文的结构化 facts 块（主产物，直通引擎）。
// facts 为空时返回空串，调用方回退 Bom。
func (r ExtractResult) FactsBlock() string {
	f := strings.TrimSpace(r.Facts)
	if f == "" || f == "null" {
		return ""
	}
	return "<结构化facts>\n" + f + "\n</结构化facts>\n"
}

var markdownImageTargetRE = regexp.MustCompile(`!\[[^\]]*\]\(([^)\s]+)(?:\s+(?:"[^"]*"|'[^']*'))?\)`)

func markdownImageManifest(markdown string) []map[string]any {
	seen := make(map[string]struct{})
	manifest := make([]map[string]any, 0)
	for _, match := range markdownImageTargetRE.FindAllStringSubmatch(markdown, -1) {
		if len(match) < 2 {
			continue
		}
		ref := strings.Trim(strings.TrimSpace(match[1]), "<>")
		if ref == "" {
			continue
		}
		if _, ok := seen[ref]; ok {
			continue
		}
		seen[ref] = struct{}{}
		manifest = append(manifest, map[string]any{"index": len(manifest), "ref": ref})
	}
	return manifest
}

// ExtractBOM 把页面图（含 OCR 文本层）转发给独立服务 quote-vision 做结构化抽取。
// 单一入口、单份提示词：抽取提示词/解析逻辑只存在于 quote-vision，不再随 app 镜像发布。
func ExtractBOM(ctx context.Context, images [][]byte, ocrText string) (ExtractResult, error) {
	type img struct {
		Index   int    `json:"index"`
		DataB64 string `json:"data_b64"`
	}
	ims := make([]img, 0, len(images))
	for i, b := range images {
		if len(b) > 0 {
			ims = append(ims, img{Index: i, DataB64: base64.StdEncoding.EncodeToString(b)})
		}
	}
	if len(ims) == 0 && strings.TrimSpace(ocrText) == "" {
		return ExtractResult{}, nil
	}
	manifest := markdownImageManifest(ocrText)
	body, _ := json.Marshal(map[string]any{
		"images": ims, "ocr_text": ocrText, "image_manifest": manifest,
	})
	url := strings.TrimSpace(os.Getenv("QUOTE_VISION_URL"))
	if url == "" {
		url = "http://quote-vision:8794/extract"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return ExtractResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return ExtractResult{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return ExtractResult{}, err
	}
	if resp.StatusCode != http.StatusOK {
		message := strings.TrimSpace(string(data))
		if len(message) > 512 {
			message = message[:512]
		}
		if message == "" {
			return ExtractResult{}, fmt.Errorf("quote-vision status %d", resp.StatusCode)
		}
		return ExtractResult{}, fmt.Errorf("quote-vision status %d: %s", resp.StatusCode, message)
	}
	var out struct {
		Bom        string          `json:"bom"`
		Facts      json.RawMessage `json:"facts"`
		ImageCheck map[string]any  `json:"image_check"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return ExtractResult{}, err
	}
	if out.ImageCheck != nil {
		if ok, exists := out.ImageCheck["ok"].(bool); exists && !ok {
			return ExtractResult{}, fmt.Errorf("quote-vision image recall incomplete")
		}
	}
	res := ExtractResult{Bom: out.Bom}
	if len(out.Facts) > 0 {
		res.Facts = string(out.Facts)
	}
	return res, nil
}

// ImageAttachmentID assigns pure-image uploads a stable platform-side content ID.
func ImageAttachmentID(images [][]byte) string {
	hash := sha256.New()
	for _, image := range images {
		_, _ = fmt.Fprintf(hash, "%d:", len(image))
		_, _ = hash.Write(image)
	}
	return fmt.Sprintf("image-%x", hash.Sum(nil))
}

// MaterializeSnapshot sends platform-owned facts to the trusted quote bridge boundary.
// The token is environment-only and is never returned or logged here.
// MarkEvidenceOnly records that an attachment is valid design evidence but does
// not contain a standalone quote line snapshot. It keeps quote_analyze_attachment
// from treating that normal case as a missing/failed attachment.
func MarkEvidenceOnly(ctx context.Context, attachmentID string) error {
	attachmentID = strings.TrimSpace(attachmentID)
	if attachmentID == "" {
		return fmt.Errorf("quote evidence: empty attachment id")
	}
	token := os.Getenv("QUOTE_MATERIALIZE_TOKEN")
	if strings.TrimSpace(token) == "" {
		return fmt.Errorf("quote evidence: token is not configured")
	}
	body, err := json.Marshal(map[string]any{
		"attachment_id": attachmentID,
		"status":        "evidence_only",
	})
	if err != nil {
		return err
	}
	url := strings.TrimSpace(os.Getenv("QUOTE_MATERIALIZE_URL"))
	if url == "" {
		url = "http://quote-bridge-gen:8793/api/internal/attachment_snapshot"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Quote-Materialize-Token", token)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("quote evidence status %d: %s", resp.StatusCode, strings.TrimSpace(string(message)))
	}
	return nil
}

func MaterializeSnapshot(ctx context.Context, attachmentID, facts string) error {
	attachmentID = strings.TrimSpace(attachmentID)
	if attachmentID == "" {
		return fmt.Errorf("quote materialization: empty attachment id")
	}
	token := os.Getenv("QUOTE_MATERIALIZE_TOKEN")
	if strings.TrimSpace(token) == "" {
		return fmt.Errorf("quote materialization: token is not configured")
	}
	var factsObject map[string]any
	if err := json.Unmarshal([]byte(facts), &factsObject); err != nil || factsObject == nil {
		return fmt.Errorf("quote materialization: invalid facts object")
	}
	if _, ok := factsObject["items"].([]any); !ok {
		return fmt.Errorf("quote materialization: facts.items must be an array")
	}
	body, err := json.Marshal(map[string]any{
		"attachment_id": attachmentID,
		"facts":         factsObject,
	})
	if err != nil {
		return err
	}
	url := strings.TrimSpace(os.Getenv("QUOTE_MATERIALIZE_URL"))
	if url == "" {
		url = "http://quote-bridge-gen:8793/api/internal/attachment_snapshot"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Quote-Materialize-Token", token)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("quote materialization status %d: %s", resp.StatusCode, strings.TrimSpace(string(message)))
	}
	return nil
}
