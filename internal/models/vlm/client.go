package vlm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// ExtractBOM 把页面图（含 OCR 文本层）转发给独立服务 quote-vision 做结构化抽取。
// 单一入口、单份提示词：抽取提示词/解析逻辑只存在于 quote-vision，不再随 app 镜像发布。
func ExtractBOM(ctx context.Context, images [][]byte, ocrText string) (string, error) {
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
	if len(ims) == 0 {
		return "", nil
	}
	body, _ := json.Marshal(map[string]any{"images": ims, "ocr_text": ocrText})
	url := strings.TrimSpace(os.Getenv("QUOTE_VISION_URL"))
	if url == "" {
		url = "http://quote-vision:8794/extract"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("quote-vision status %d", resp.StatusCode)
	}
	var out struct {
		Bom string `json:"bom"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", err
	}
	return out.Bom, nil
}
