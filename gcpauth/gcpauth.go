// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

// Package gcpauth gives a Google Cloud service's access token, for the
// REST APIs obpl calls without Google's client libraries (Cloud Storage,
// Firestore).
package gcpauth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"
)

// Token gives the service account's access token from the
// metadata server (GCE_METADATA_HOST, else metadata.google.internal),
// fetched again a minute before it expires.
func Token(c *http.Client) func(context.Context) (string, error) {
	host := os.Getenv("GCE_METADATA_HOST")
	if host == "" {
		host = "metadata.google.internal"
	}
	var mu sync.Mutex
	var tok string
	var until time.Time
	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if tok != "" && time.Now().Before(until) {
			return tok, nil
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+"/computeMetadata/v1/instance/service-accounts/default/token", nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Metadata-Flavor", "Google")
		resp, err := c.Do(req)
		if err != nil {
			return "", fmt.Errorf("the metadata server's token: %w", err)
		}
		defer resp.Body.Close()
		var t struct {
			AccessToken string `json:"access_token"`
			ExpiresIn   int    `json:"expires_in"`
		}
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("the metadata server's token: HTTP %d", resp.StatusCode)
		}
		if err := json.NewDecoder(resp.Body).Decode(&t); err != nil || t.AccessToken == "" {
			return "", fmt.Errorf("the metadata server's token: %v", err)
		}
		tok, until = t.AccessToken, time.Now().Add(time.Duration(t.ExpiresIn)*time.Second-time.Minute)
		return tok, nil
	}
}
