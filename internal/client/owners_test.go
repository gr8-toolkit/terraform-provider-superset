// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// capturePut registers a PUT responder that stores the decoded JSON body.
func capturePut(t *testing.T, url string, status int, body *map[string]interface{}) {
	t.Helper()
	httpmock.RegisterResponder("PUT", url, func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, body))
		return httpmock.NewStringResponse(status, `{"id": 1, "result": {}}`), nil
	})
}

func registerCSRF() {
	httpmock.RegisterResponder("GET", "http://test-host/api/v1/security/csrf_token/",
		httpmock.NewStringResponder(200, `{"result": "csrf"}`))
}

func TestExceptIDs(t *testing.T) {
	assert.Equal(t, []int64{3}, ExceptIDs([]int64{1, 3, 5}, []int64{1, 5, 7}))
	assert.Nil(t, ExceptIDs([]int64{1}, []int64{1, 2}))
	assert.Nil(t, ExceptIDs(nil, []int64{1}))
	// duplicates are dropped
	assert.Equal(t, []int64{2, 4}, ExceptIDs([]int64{2, 2, 4, 1}, []int64{1}))
}

func TestMergeOwnerIDs(t *testing.T) {
	// keep 7 (not managed), drop 3 (removed from the list), keep 1, add 2
	assert.Equal(t, []int64{1, 7, 2}, mergeOwnerIDs([]int64{1, 7, 3}, []int64{1, 2}, []int64{3}))
	// nothing to remove, nothing new
	assert.Equal(t, []int64{5, 1}, mergeOwnerIDs([]int64{5, 1}, []int64{1}, nil))
	// duplicates are dropped
	assert.Equal(t, []int64{1, 2}, mergeOwnerIDs([]int64{1, 1}, []int64{2, 2}, nil))
	// removing every owner gives an empty list, not null
	assert.Equal(t, []int64{}, mergeOwnerIDs([]int64{3}, nil, []int64{3}))
}

func TestMergeOwners_AddsAndRemovesKeepingOthers(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	c := &Client{Host: "http://test-host", Token: "tok"}
	httpmock.RegisterResponder("GET", "http://test-host/api/v1/chart/7",
		httpmock.NewStringResponder(200, `{"result": {"id": 7, "owners": [{"id": 1}, {"id": 7}, {"id": 3}]}}`))
	registerCSRF()
	var body map[string]interface{}
	capturePut(t, "http://test-host/api/v1/chart/7", 200, &body)

	added, removed, err := c.MergeOwners(OwnerResourceChart, 7, []int64{1, 2}, []int64{3})
	require.NoError(t, err)
	assert.Equal(t, []int64{2}, added)
	assert.Equal(t, []int64{3}, removed)
	assert.Equal(t, map[string]interface{}{"owners": []interface{}{float64(1), float64(7), float64(2)}}, body)
}

func TestMergeOwners_NoChangeNoPut(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	c := &Client{Host: "http://test-host", Token: "tok"}
	httpmock.RegisterResponder("GET", "http://test-host/api/v1/dashboard/3",
		httpmock.NewStringResponder(200, `{"result": {"id": 3, "owners": [{"id": 2}, {"id": 9}]}}`))

	added, removed, err := c.MergeOwners(OwnerResourceDashboard, 3, []int64{2}, nil)
	require.NoError(t, err)
	assert.Empty(t, added)
	assert.Empty(t, removed)
	assert.Equal(t, 1, httpmock.GetTotalCallCount())
}

func TestMergeOwners_DuplicateRowsSendNoPut(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	// owner 2 is stored twice: the set of owners already matches, so nothing is sent
	c := &Client{Host: "http://test-host", Token: "tok"}
	httpmock.RegisterResponder("GET", "http://test-host/api/v1/dashboard/3",
		httpmock.NewStringResponder(200, `{"result": {"id": 3, "owners": [{"id": 2}, {"id": 9}, {"id": 2}]}}`))

	added, removed, err := c.MergeOwners(OwnerResourceDashboard, 3, []int64{2}, nil)
	require.NoError(t, err)
	assert.Empty(t, added)
	assert.Empty(t, removed)
	assert.Equal(t, 1, httpmock.GetTotalCallCount())
}

func TestMergeOwners_DatasetKeepsAlwaysFilterMainDttm(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	c := &Client{Host: "http://test-host", Token: "tok"}
	httpmock.RegisterResponder("GET", "http://test-host/api/v1/dataset/9",
		httpmock.NewStringResponder(200, `{"result": {"id": 9, "always_filter_main_dttm": true, "owners": []}}`))
	registerCSRF()
	var body map[string]interface{}
	capturePut(t, "http://test-host/api/v1/dataset/9", 200, &body)

	added, _, err := c.MergeOwners(OwnerResourceDataset, 9, []int64{1}, nil)
	require.NoError(t, err)
	assert.Equal(t, []int64{1}, added)
	assert.Equal(t, true, body["always_filter_main_dttm"])
	assert.Equal(t, []interface{}{float64(1)}, body["owners"])
}

func TestMergeOwners_PutError(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	c := &Client{Host: "http://test-host", Token: "tok"}
	httpmock.RegisterResponder("GET", "http://test-host/api/v1/chart/7",
		httpmock.NewStringResponder(200, `{"result": {"id": 7, "owners": []}}`))
	registerCSRF()
	httpmock.RegisterResponder("PUT", "http://test-host/api/v1/chart/7",
		httpmock.NewStringResponder(403, `{"message": "Forbidden"}`))

	_, _, err := c.MergeOwners(OwnerResourceChart, 7, []int64{1}, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "status code: 403")
}

func TestMergeOwners_GetError(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	c := &Client{Host: "http://test-host", Token: "tok"}
	httpmock.RegisterResponder("GET", "http://test-host/api/v1/chart/7",
		httpmock.NewStringResponder(404, `{"message": "Not found"}`))

	_, _, err := c.MergeOwners(OwnerResourceChart, 7, []int64{1}, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "status code: 404")
}

// updateFailedBody is the body of the 422 that Superset returns when the database rejects an update.
const updateFailedBody = `{"message": "Dashboard could not be updated."}`

// countDashboardPuts registers a PUT responder for dashboard 3 that answers with statuses in turn,
// repeating the last one, and with body every time.
func countDashboardPuts(body string, statuses ...int) *int {
	calls := 0
	httpmock.RegisterResponder("PUT", "http://test-host/api/v1/dashboard/3", func(*http.Request) (*http.Response, error) {
		status := statuses[len(statuses)-1]
		if calls < len(statuses) {
			status = statuses[calls]
		}
		calls++
		return httpmock.NewStringResponse(status, body), nil
	})
	return &calls
}

func TestMergeOwners_RetriesUpdateConflict(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	fastRetries(t)

	c := &Client{Host: "http://test-host", Token: "tok"}
	httpmock.RegisterResponder("GET", "http://test-host/api/v1/dashboard/3",
		httpmock.NewStringResponder(200, `{"result": {"id": 3, "owners": [{"id": 9}]}}`))
	registerCSRF()
	puts := countDashboardPuts(updateFailedBody, 422, 200)

	added, _, err := c.MergeOwners(OwnerResourceDashboard, 3, []int64{2}, nil)
	require.NoError(t, err)
	assert.Equal(t, []int64{2}, added)
	assert.Equal(t, 2, *puts)
}

func TestMergeOwners_ConflictSettledByOtherUpdate(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	fastRetries(t)

	c := &Client{Host: "http://test-host", Token: "tok"}
	gets := 0
	httpmock.RegisterResponder("GET", "http://test-host/api/v1/dashboard/3", func(*http.Request) (*http.Response, error) {
		gets++
		if gets == 1 {
			return httpmock.NewStringResponse(200, `{"result": {"id": 3, "owners": [{"id": 9}]}}`), nil
		}
		// the parallel update that won the race already added owner 2
		return httpmock.NewStringResponse(200, `{"result": {"id": 3, "owners": [{"id": 9}, {"id": 2}]}}`), nil
	})
	registerCSRF()
	puts := countDashboardPuts(updateFailedBody, 422)

	added, _, err := c.MergeOwners(OwnerResourceDashboard, 3, []int64{2}, nil)
	require.NoError(t, err)
	assert.Empty(t, added)
	assert.Equal(t, 1, *puts)
}

func TestMergeOwners_GivesUpOnRepeatedConflict(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	fastRetries(t)

	c := &Client{Host: "http://test-host", Token: "tok"}
	httpmock.RegisterResponder("GET", "http://test-host/api/v1/dashboard/3",
		httpmock.NewStringResponder(200, `{"result": {"id": 3, "owners": []}}`))
	registerCSRF()
	puts := countDashboardPuts(updateFailedBody, 422)

	_, _, err := c.MergeOwners(OwnerResourceDashboard, 3, []int64{2}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status code: 422")
	assert.Equal(t, ownerUpdateAttempts, *puts)
}

func TestMergeOwners_ValidationErrorNotRetried(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	fastRetries(t)

	c := &Client{Host: "http://test-host", Token: "tok"}
	httpmock.RegisterResponder("GET", "http://test-host/api/v1/dashboard/3",
		httpmock.NewStringResponder(200, `{"result": {"id": 3, "owners": []}}`))
	registerCSRF()
	puts := countDashboardPuts(`{"message": {"owners": ["Owners are invalid"]}}`, 422)

	_, _, err := c.MergeOwners(OwnerResourceDashboard, 3, []int64{999}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Owners are invalid")
	assert.Equal(t, 1, *puts)
}

func TestMergeOwners_ParallelUpdatesOfOneObjectRunInTurn(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	// a fake dashboard 3: GET returns its owners, PUT replaces them a little later
	var mu sync.Mutex
	owners := []int64{9}
	puts := 0
	httpmock.RegisterResponder("GET", "http://test-host/api/v1/dashboard/3", func(*http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		list := make([]map[string]int64, 0, len(owners))
		for _, id := range owners {
			list = append(list, map[string]int64{"id": id})
		}
		return httpmock.NewJsonResponse(200, map[string]interface{}{"result": map[string]interface{}{"id": 3, "owners": list}})
	})
	registerCSRF()
	httpmock.RegisterResponder("PUT", "http://test-host/api/v1/dashboard/3", func(req *http.Request) (*http.Response, error) {
		var body struct {
			Owners []int64 `json:"owners"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		owners = body.Owners
		puts++
		return httpmock.NewStringResponse(200, `{}`), nil
	})

	// ten modules add the same owners to the same dashboard at once
	c := &Client{Host: "http://test-host", Token: "tok"}
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := c.MergeOwners(OwnerResourceDashboard, 3, []int64{1, 2}, nil)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, 1, puts)
	assert.Equal(t, []int64{9, 1, 2}, owners)
}
