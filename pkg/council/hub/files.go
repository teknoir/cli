package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/teknoir/cli/pkg/council/internal/botapi"
)

// File transfer headers and limits matching the hub's W3-B1 contract.
const (
	HeaderClaim    = "X-Teknoir-Claim"
	HeaderFileName = "X-Teknoir-File-Name"
	// MaxFileBytes is the largest attachment or artifact transferred (10 MiB).
	MaxFileBytes        = 10 << 20
	fileTransferTimeout = 60 * time.Second
)

// UploadedFile is the hub's metadata response from POST /council/turns/:turn/files.
type UploadedFile struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// DownloadFile fetches one bound attachment for a running turn with its claim id.
// It reads at most MaxFileBytes + 1 bytes and fails closed if the response exceeds MaxFileBytes.
func (c *Client) DownloadFile(ctx context.Context, turnID, claimID, fileID string) ([]byte, error) {
	key, err := botapi.Key(c.keyFile)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, fileTransferTimeout)
	defer cancel()

	path := "/council/turns/" + url.PathEscape(turnID) + "/files/" + url.PathEscape(fileID)
	u := c.base + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/octet-stream, application/json")
	req.Header.Set("User-Agent", userAgent())
	req.Header.Set("X-Teknoir-Council", c.councilH)
	req.Header.Set(HeaderClaim, claimID)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxResult))
		e := errorOf(http.MethodGet, stripQuery(u), resp.StatusCode, raw)
		e.RetryAfter = retryAfterOf(resp.Header.Get("Retry-After"))
		return nil, e
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read attachment body: %w", err)
	}
	if len(raw) > MaxFileBytes {
		return nil, fmt.Errorf("attachment exceeds %d byte limit", MaxFileBytes)
	}
	return raw, nil
}

// UploadArtifact uploads one regular file from outbox/ as a Coder artifact for a running turn.
func (c *Client) UploadArtifact(ctx context.Context, turnID, claimID, name string, data []byte) (*UploadedFile, error) {
	if len(data) > MaxFileBytes {
		return nil, fmt.Errorf("artifact exceeds %d byte limit", MaxFileBytes)
	}
	key, err := botapi.Key(c.keyFile)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, fileTransferTimeout)
	defer cancel()

	path := "/council/turns/" + url.PathEscape(turnID) + "/files"
	u := c.base + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", userAgent())
	req.Header.Set("X-Teknoir-Council", c.councilH)
	req.Header.Set(HeaderClaim, claimID)
	req.Header.Set(HeaderFileName, name)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResult))
	if err != nil {
		return nil, fmt.Errorf("failed to read artifact response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		e := errorOf(http.MethodPost, stripQuery(u), resp.StatusCode, raw)
		e.RetryAfter = retryAfterOf(resp.Header.Get("Retry-After"))
		return nil, e
	}
	var wrap struct {
		File UploadedFile `json:"file"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return nil, fmt.Errorf("failed to decode artifact response: %w", err)
	}
	return &wrap.File, nil
}
