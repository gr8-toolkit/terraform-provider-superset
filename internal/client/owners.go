// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// OwnerResource is a Superset REST resource that carries an owners list.
type OwnerResource string

const (
	OwnerResourceDataset   OwnerResource = "dataset"
	OwnerResourceChart     OwnerResource = "chart"
	OwnerResourceDashboard OwnerResource = "dashboard"
)

// getObject returns the "result" of GET /api/v1/<kind>/<id>.
func (c *Client) getObject(kind OwnerResource, id int64) (map[string]interface{}, error) {
	resp, err := c.DoRequest("GET", fmt.Sprintf("/api/v1/%s/%d", kind, id), nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("failed to fetch %s %d, status code: %d, response: %s", kind, id, resp.StatusCode, string(body))
	}

	var result struct {
		Result map[string]interface{} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return result.Result, nil
}

// ownerIDs extracts the owner IDs from a GET result, keeping their order.
func ownerIDs(object map[string]interface{}) []int64 {
	raw, _ := object["owners"].([]interface{})
	ids := make([]int64, 0, len(raw))
	for _, o := range raw {
		if owner, ok := o.(map[string]interface{}); ok {
			if id, ok := owner["id"].(float64); ok {
				ids = append(ids, int64(id))
			}
		}
	}
	return ids
}

// ExceptIDs returns the IDs of ids that are not in exclude, without duplicates, in their order in ids.
func ExceptIDs(ids, exclude []int64) []int64 {
	skip := make(map[int64]bool, len(exclude)+len(ids))
	for _, id := range exclude {
		skip[id] = true
	}
	var out []int64
	for _, id := range ids {
		if !skip[id] {
			skip[id] = true
			out = append(out, id)
		}
	}
	return out
}

// mergeOwnerIDs keeps the current owners except those in remove, then appends the IDs of add that are missing.
func mergeOwnerIDs(current, add, remove []int64) []int64 {
	merged := append([]int64{}, ExceptIDs(current, remove)...)
	return append(merged, ExceptIDs(add, merged)...)
}

// ownerLocks holds one mutex per object, so that owner updates of the same object run one after another.
// Modules of different bundles share objects and update them in parallel in one run. Superset has no unique
// key on its owner tables, so two parallel PUTs that add the same owner store it twice, and every later
// PUT that removes this owner then fails.
var (
	ownerLocksMu sync.Mutex
	ownerLocks   = map[string]*sync.Mutex{}
)

// lockOwners locks the owners of one object and returns the function that unlocks them.
func (c *Client) lockOwners(kind OwnerResource, id int64) func() {
	key := fmt.Sprintf("%s/%s/%d", c.Host, kind, id)
	ownerLocksMu.Lock()
	mu, ok := ownerLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		ownerLocks[key] = mu
	}
	ownerLocksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// ownerUpdateAttempts is how many times MergeOwners reads, merges and writes the owners. Superset answers
// 422 "could not be updated" when parallel updates race to create the same row, such as the owner:<id> tag
// of TAGGING_SYSTEM or a schema permission. The next attempt finds the row and succeeds.
const ownerUpdateAttempts = 3

// updateFailedMessage is part of the message of the 422 that Superset returns when the database rejects an
// update, such as "Dashboard could not be updated.". Only this 422 is retried: others, such as
// "Owners are invalid", fail the same way every time.
const updateFailedMessage = "could not be updated"

// MergeOwners adds the owners in add and removes the owners in remove on a dataset, chart or dashboard.
// Every other current owner is kept. No PUT is sent when the set of owners would not change.
// It returns the owners it added and removed: both are empty when nothing changed.
func (c *Client) MergeOwners(kind OwnerResource, id int64, add, remove []int64) (added, removed []int64, err error) {
	defer c.lockOwners(kind, id)()
	for attempt := 0; ; attempt++ {
		var retry bool
		added, removed, retry, err = c.mergeOwnersOnce(kind, id, add, remove)
		if !retry || attempt == ownerUpdateAttempts-1 {
			return added, removed, err
		}
		time.Sleep(retryDelay(nil, attempt))
	}
}

// mergeOwnersOnce does one read, merge and write for MergeOwners. retry reports a failed PUT that
// the next attempt can fix.
func (c *Client) mergeOwnersOnce(kind OwnerResource, id int64, add, remove []int64) (added, removed []int64, retry bool, err error) {
	object, err := c.getObject(kind, id)
	if err != nil {
		return nil, nil, false, err
	}
	current := ownerIDs(object)
	merged := mergeOwnerIDs(current, add, remove)
	added, removed = ExceptIDs(merged, current), ExceptIDs(current, merged)
	if len(added) == 0 && len(removed) == 0 {
		return nil, nil, false, nil
	}

	payload := map[string]interface{}{"owners": merged}
	// DatasetPutSchema loads always_filter_main_dttm with load_default=False, so a PUT
	// without it resets the flag. Send the current value to keep it.
	if kind == OwnerResourceDataset {
		if v, ok := object["always_filter_main_dttm"].(bool); ok {
			payload["always_filter_main_dttm"] = v
		}
	}

	csrfToken, cookies, err := c.GetCSRFToken()
	if err != nil {
		return nil, nil, false, err
	}
	headers := map[string]string{"X-CSRFToken": csrfToken, "Referer": c.Host}

	resp, err := c.DoRequestWithHeadersAndCookies("PUT", fmt.Sprintf("/api/v1/%s/%d", kind, id), payload, headers, cookies)
	if err != nil {
		return nil, nil, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		retry = resp.StatusCode == http.StatusUnprocessableEntity && strings.Contains(string(body), updateFailedMessage)
		return nil, nil, retry, fmt.Errorf("failed to set owners of %s %d, status code: %d, response: %s", kind, id, resp.StatusCode, string(body))
	}
	return added, removed, false, nil
}
