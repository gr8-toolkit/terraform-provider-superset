// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fastRetries shortens the retry delays for the duration of the test.
func fastRetries(t *testing.T) {
	t.Helper()
	base, limit := retryBaseDelay, maxRetryDelay
	retryBaseDelay, maxRetryDelay = time.Millisecond, 4*time.Millisecond
	t.Cleanup(func() { retryBaseDelay, maxRetryDelay = base, limit })
}

func TestDoRequest_RetriesTooManyRequestsAndResendsBody(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	fastRetries(t)

	var bodies []string
	httpmock.RegisterResponder("PUT", "http://test-host/api/v1/chart/7", func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		bodies = append(bodies, string(raw))
		if len(bodies) < 3 {
			return httpmock.NewStringResponse(429, `{"errors": [{"message": "429 Too Many Requests"}]}`), nil
		}
		return httpmock.NewStringResponse(200, `{}`), nil
	})

	c := &Client{Host: "http://test-host", Token: "tok"}
	resp, err := c.DoRequest("PUT", "/api/v1/chart/7", map[string]interface{}{"owners": []int64{1}})
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, []string{`{"owners":[1]}`, `{"owners":[1]}`, `{"owners":[1]}`}, bodies)
}

func TestDoRequest_GivesUpAfterMaxRetries(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	fastRetries(t)

	httpmock.RegisterResponder("GET", "http://test-host/api/v1/chart/7",
		httpmock.NewStringResponder(429, `{"errors": [{"message": "429 Too Many Requests"}]}`))

	c := &Client{Host: "http://test-host", Token: "tok"}
	resp, err := c.DoRequest("GET", "/api/v1/chart/7", nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 429, resp.StatusCode)
	assert.Equal(t, maxRetries+1, httpmock.GetTotalCallCount())
}

func TestImport_RetriesTooManyRequests(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	fastRetries(t)

	registerCSRF()
	posts := 0
	httpmock.RegisterResponder("POST", "http://test-host/api/v1/chart/import/", func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		assert.Contains(t, string(raw), "zip-bytes")
		posts++
		if posts == 1 {
			return httpmock.NewStringResponse(429, `{}`), nil
		}
		return httpmock.NewStringResponse(200, `{"message": "OK"}`), nil
	})

	c := &Client{Host: "http://test-host", Token: "tok"}
	require.NoError(t, c.ImportChart([]byte("zip-bytes"), true, ""))
	assert.Equal(t, 2, posts)
}

func TestRetryDelay(t *testing.T) {
	retryAfter := func(value string) *http.Response {
		return &http.Response{Header: http.Header{"Retry-After": []string{value}}}
	}
	assert.Equal(t, 2*time.Second, retryDelay(retryAfter("2"), 0))
	// a long Retry-After, even one that overflows time.Duration, waits at most maxRetryDelay
	assert.Equal(t, maxRetryDelay, retryDelay(retryAfter("3600"), 0))
	assert.Equal(t, maxRetryDelay, retryDelay(retryAfter("99999999999"), 0))

	for attempt := 0; attempt < 10; attempt++ {
		d := retryDelay(nil, attempt)
		want := retryBaseDelay << attempt
		if want > maxRetryDelay {
			want = maxRetryDelay
		}
		assert.GreaterOrEqual(t, d, want)
		assert.LessOrEqual(t, d, want+want/2)
	}
}
