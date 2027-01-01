// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package loginweb

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// A provider is a confidential OAuth client, with a fixed identity endpoint.
type provider struct {
	name, id, secret, authorize, token, identity string
}

func random() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func (p provider) authURL(callback, state, verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{"client_id": {p.id}, "redirect_uri": {callback}, "response_type": {"code"}, "state": {state},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}}
	if p.name == "google" {
		q.Set("scope", "openid")
	}
	return p.authorize + "?" + q.Encode()
}

// identify exchanges the authorization code, then asks the provider for
// the subject of that access token. Only the subject leaves this function.
// Google UserInfo is an authenticated OIDC response; no ID token is parsed.
func (p provider) identify(ctx context.Context, client *http.Client, callback, code, verifier string) (string, error) {
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {p.id}, "client_secret": {p.secret},
		"redirect_uri": {callback}, "code": {code}, "code_verifier": {verifier}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.token, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var token struct {
		Access string `json:"access_token"`
		Kind   string `json:"token_type"`
	}
	if err := providerJSON(client, req, &token); err != nil || token.Access == "" || !strings.EqualFold(token.Kind, "bearer") {
		return "", errors.New("provider token exchange failed")
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, p.identity, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token.Access)
	if p.name == "github" {
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		var identity struct {
			ID uint64 `json:"id"`
		}
		if err := providerJSON(client, req, &identity); err != nil || identity.ID == 0 {
			return "", errors.New("GitHub identity lookup failed")
		}
		return strconv.FormatUint(identity.ID, 10), nil
	}
	var identity struct {
		Sub string `json:"sub"`
	}
	if err := providerJSON(client, req, &identity); err != nil || !validSubject(identity.Sub) {
		return "", errors.New("Google identity lookup failed")
	}
	return identity.Sub, nil
}

func validSubject(s string) bool {
	if len(s) == 0 || len(s) > 255 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func providerJSON(client *http.Client, req *http.Request, result any) error {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "obpl-server")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("provider returned an unsuccessful status")
	}
	const max = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil || len(raw) > max {
		return errors.New("provider response could not be read")
	}
	return json.Unmarshal(raw, result)
}
