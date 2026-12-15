// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Global database cache — shared across all Client instances in the same process.
var (
	globalDatabasesCache      []map[string]interface{}
	globalDatabasesCacheTime  time.Time
	globalDatabasesCacheTTL   = 5 * time.Minute
	globalDatabasesCacheMutex sync.RWMutex
)

// ClearGlobalDatabaseCache clears the global database cache.
// Call this in tests that exercise database-related code.
func ClearGlobalDatabaseCache() {
	globalDatabasesCacheMutex.Lock()
	defer globalDatabasesCacheMutex.Unlock()
	globalDatabasesCache = nil
	globalDatabasesCacheTime = time.Time{}
	fmt.Printf("DEBUG ClearGlobalDatabaseCache: Global database cache cleared\n")
}

// ErrNotFound is wrapped by the errors of lookups that find no object.
var ErrNotFound = errors.New("not found")

// maxRetries is how many more times a request is sent after Superset answers 429 Too Many Requests
// (RATELIMIT_APPLICATION in superset_config.py).
const maxRetries = 5

// retryBaseDelay is the wait before the first retry. It doubles on every retry, up to maxRetryDelay.
var (
	retryBaseDelay = 500 * time.Millisecond
	maxRetryDelay  = 8 * time.Second
)

// retryDelay returns the wait before retry number attempt (0-based): the Retry-After header in seconds,
// at most maxRetryDelay, if the response has one, otherwise a doubling delay with up to 50% random jitter,
// so that parallel requests do not retry at the same moment.
func retryDelay(resp *http.Response, attempt int) time.Duration {
	if resp != nil {
		if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs >= 0 {
			if secs > int(maxRetryDelay/time.Second) {
				return maxRetryDelay
			}
			return time.Duration(secs) * time.Second
		}
	}
	d := retryBaseDelay << attempt
	if d <= 0 || d > maxRetryDelay {
		d = maxRetryDelay
	}
	return d + time.Duration(rand.Int63n(int64(d)/2+1))
}

// send sends req and sends it again, up to maxRetries times, while Superset answers 429 Too Many Requests.
// A rejected request was not processed, so sending it again is safe. The last response is returned.
func send(req *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusTooManyRequests || attempt == maxRetries || !rewindBody(req) {
			return resp, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		time.Sleep(retryDelay(resp, attempt))
	}
}

// rewindBody gives req a fresh copy of its body, so that it can be sent again. It reports whether it could.
func rewindBody(req *http.Request) bool {
	if req.Body == nil || req.Body == http.NoBody {
		return true
	}
	if req.GetBody == nil {
		return false
	}
	body, err := req.GetBody()
	if err != nil {
		return false
	}
	req.Body = body
	return true
}

// Client holds the connection details and auth token for the Superset API.
type Client struct {
	Host     string
	Username string
	Password string
	Provider string
	Token    string
	Cookies  []*http.Cookie
}

// NewClient creates and authenticates a new Superset client.
func NewClient(host, username, password, provider string) (*Client, error) {
	c := &Client{
		Host:     host,
		Username: username,
		Password: password,
		Provider: provider,
	}
	if err := c.authenticate(); err != nil {
		return nil, err
	}
	return c, nil
}

// authenticate obtains a JWT from Superset and stores it on the client.
func (c *Client) authenticate() error {
	url := fmt.Sprintf("%s/api/v1/security/login", c.Host)
	payload := map[string]string{
		"username": c.Username,
		"password": c.Password,
		"provider": c.Provider,
	}
	jsonPayload, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonPayload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := send(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to authenticate with Superset, status code: %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err != nil {
		return err
	}

	token, ok := result["access_token"].(string)
	if !ok {
		return fmt.Errorf("failed to retrieve access token from response")
	}

	c.Token = token
	c.Cookies = resp.Cookies()
	return nil
}

// DoRequest sends a JSON request with the Bearer token.
func (c *Client) DoRequest(method, endpoint string, payload interface{}) (*http.Response, error) {
	url := fmt.Sprintf("%s%s", c.Host, endpoint)
	var jsonPayload []byte
	var err error
	if payload != nil {
		jsonPayload, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
	}

	req, err := http.NewRequest(method, url, bytes.NewBuffer(jsonPayload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", c.Token))
	return send(req)
}

// DoRequestWithHeadersAndCookies sends a JSON request with custom headers and cookies.
func (c *Client) DoRequestWithHeadersAndCookies(method, endpoint string, payload interface{}, headers map[string]string, cookies []*http.Cookie) (*http.Response, error) {
	url := fmt.Sprintf("%s%s", c.Host, endpoint)
	var jsonPayload []byte
	var err error
	if payload != nil {
		jsonPayload, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
	}

	req, err := http.NewRequest(method, url, bytes.NewBuffer(jsonPayload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", c.Token))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	return send(req)
}

// GetCSRFToken fetches a fresh CSRF token and the associated cookies.
func (c *Client) GetCSRFToken() (string, []*http.Cookie, error) {
	resp, err := c.DoRequestWithHeadersAndCookies("GET", "/api/v1/security/csrf_token/", nil,
		map[string]string{"Referer": c.Host}, nil)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("failed to get CSRF token, status code: %d", resp.StatusCode)
	}

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", nil, err
	}

	token, ok := result["result"].(string)
	if !ok {
		return "", nil, fmt.Errorf("failed to retrieve CSRF token from response")
	}
	return token, resp.Cookies(), nil
}
