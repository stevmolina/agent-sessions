package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/usuario/sessions/internal/store"
)

// UploadHTTP pushes chats to brain-mcp over HTTP (POST /api/v1/sessions/upload)
// instead of a direct database connection. The server takes the owner from
// the bearer token, so no owner is sent here. Direct database mode (Push)
// stays the default and is unchanged; this runs only when the caller sets
// SESSIONS_UPLOAD_URL and SESSIONS_UPLOAD_TOKEN.
type uploadTurn struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

type uploadItem struct {
	Source    string       `json:"source"`
	ID        string       `json:"id"`
	Provider  string       `json:"provider,omitempty"`
	Machine   string       `json:"machine,omitempty"`
	Title     string       `json:"title,omitempty"`
	CWD       string       `json:"cwd,omitempty"`
	StartedAt string       `json:"started_at,omitempty"`
	UpdatedAt string       `json:"updated_at,omitempty"`
	Turns     []uploadTurn `json:"turns"`
}

func strptr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// UploadHTTP uploads rows in batches of 50, the server cap.
func UploadHTTP(ctx context.Context, rows []store.ExportRow, baseURL, token, machine string) (Stats, error) {
	var stats Stats
	client := &http.Client{Timeout: 60 * time.Second}
	url := strings.TrimRight(baseURL, "/") + "/api/v1/sessions/upload"
	for start := 0; start < len(rows); start += 50 {
		end := start + 50
		if end > len(rows) {
			end = len(rows)
		}
		items := make([]uploadItem, 0, end-start)
		for _, row := range rows[start:end] {
			turns := make([]uploadTurn, 0, len(row.Turns))
			for _, turn := range row.Turns {
				turns = append(turns, uploadTurn{Role: turn.Role, Text: turn.Text})
			}
			items = append(items, uploadItem{
				Source: row.Source, ID: row.ID, Provider: row.Provider, Machine: machine,
				Title: row.Title, CWD: strptr(row.CWD), StartedAt: strptr(row.StartedAt), UpdatedAt: strptr(row.UpdatedAt),
				Turns: turns,
			})
		}
		body, err := json.Marshal(map[string]any{"sessions": items})
		if err != nil {
			return stats, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return stats, err
		}
		req.Header.Set("content-type", "application/json")
		req.Header.Set("authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			stats.Failed += end - start
			return stats, err
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			stats.Failed += end - start
			return stats, fmt.Errorf("upload failed: %s: %s", resp.Status, strings.TrimSpace(string(respBody)))
		}
		stats.Uploaded += end - start
	}
	return stats, nil
}
