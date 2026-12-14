// Package objstore keeps files in a Supabase Storage bucket, through its REST
// API, with the project's secret key.
package objstore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Bucket is one Supabase Storage bucket.
type Bucket struct {
	base, bucket, key string
	http              *http.Client
}

// New returns the bucket name of the project at supabaseURL. key is the
// secret key (sb_secret_...) or the legacy service_role key.
func New(supabaseURL, key, name string) *Bucket {
	return &Bucket{base: strings.TrimRight(supabaseURL, "/") + "/storage/v1", bucket: name, key: key,
		http: &http.Client{Timeout: 2 * time.Minute}}
}

func (b *Bucket) do(ctx context.Context, method, path, contentType string, body []byte, upsert bool) error {
	req, err := http.NewRequestWithContext(ctx, method, b.base+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("apikey", b.key)
	// Legacy service_role keys are JWTs and go in Authorization as well. The
	// new sb_secret_ keys are not JWTs: the gateway takes them from apikey.
	if !strings.HasPrefix(b.key, "sb_") {
		req.Header.Set("Authorization", "Bearer "+b.key)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if upsert {
		req.Header.Set("x-upsert", "true")
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("storage %s: HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func escape(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// Put stores data at path, replacing what is there.
func (b *Bucket) Put(ctx context.Context, path, contentType string, data []byte) error {
	return b.do(ctx, http.MethodPost, "/object/"+url.PathEscape(b.bucket)+"/"+escape(path), contentType, data, true)
}

// Delete removes the files at paths. Missing files are not an error.
func (b *Bucket) Delete(ctx context.Context, paths ...string) error {
	if len(paths) == 0 {
		return nil
	}
	body, err := json.Marshal(map[string][]string{"prefixes": paths})
	if err != nil {
		return err
	}
	return b.do(ctx, http.MethodDelete, "/object/"+url.PathEscape(b.bucket), "application/json", body, false)
}
