// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"terraform-provider-superset/internal/client"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func int64Set(t *testing.T, values ...int64) types.Set {
	t.Helper()
	elems := make([]attr.Value, 0, len(values))
	for _, v := range values {
		elems = append(elems, types.Int64Value(v))
	}
	s, diags := types.SetValue(types.Int64Type, elems)
	require.False(t, diags.HasError())
	return s
}

func TestOwnerIDsFromSet(t *testing.T) {
	ctx := context.Background()

	ids, ok, err := ownerIDsFromSet(ctx, types.SetNull(types.Int64Type))
	assert.NoError(t, err)
	assert.False(t, ok)
	assert.Nil(t, ids)

	_, _, err = ownerIDsFromSet(ctx, int64Set(t))
	assert.ErrorContains(t, err, "must not be empty")

	ids, ok, err = ownerIDsFromSet(ctx, int64Set(t, 9, 1, 5))
	assert.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, []int64{1, 5, 9}, ids)
}

func TestReadUUIDsFromDir(t *testing.T) {
	root := setupTestExportDir(t)
	// a second file with the uuid of dataset_a is read once
	require.NoError(t, os.WriteFile(filepath.Join(root, "datasets", "db_alpha", "dataset_a_copy.yaml"),
		[]byte("table_name: dataset_a\nuuid: aaaa-1111\n"), 0644))

	uuids, err := readUUIDsFromDir(root, "datasets/", nil)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"aaaa-1111", "bbbb-2222"}, uuids)

	uuids, err = readUUIDsFromDir(root, "datasets/", compileSkipPatterns([]string{`dataset_b\.yaml`}))
	require.NoError(t, err)
	assert.Equal(t, []string{"aaaa-1111"}, uuids)

	uuids, err = readUUIDsFromDir(root, "missing/", nil)
	require.NoError(t, err)
	assert.Empty(t, uuids)
}

// chartDir writes one chart file with uuid c-1 and mocks its lookup to id 11 and its current owners.
func chartDir(t *testing.T, currentOwners string) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "charts"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "charts", "a.yaml"), []byte("slice_name: A\nuuid: c-1\n"), 0644))
	httpmock.RegisterResponder("GET", `=~^http://test-host/api/v1/chart/\?q=`,
		httpmock.NewStringResponder(200, `{"result": [{"id": 11}]}`))
	httpmock.RegisterResponder("GET", "http://test-host/api/v1/chart/11",
		httpmock.NewStringResponder(200, `{"result": {"id": 11, "owners": `+currentOwners+`}}`))
	httpmock.RegisterResponder("GET", "http://test-host/api/v1/security/csrf_token/",
		httpmock.NewStringResponder(200, `{"result": "csrf"}`))
	return root
}

func capturedOwners(t *testing.T) *[]interface{} {
	t.Helper()
	var owners []interface{}
	httpmock.RegisterResponder("PUT", "http://test-host/api/v1/chart/11", func(req *http.Request) (*http.Response, error) {
		var body map[string]interface{}
		require.NoError(t, json.NewDecoder(req.Body).Decode(&body))
		owners, _ = body["owners"].([]interface{})
		return httpmock.NewStringResponse(200, `{"id": 11, "result": {}}`), nil
	})
	return &owners
}

func TestSetOwnersFromDir_AddsAndKeepsOthers(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	// 1 = superset, 40 = an analyst who added themselves in the UI
	root := chartDir(t, `[{"id": 1}, {"id": 40}]`)
	owners := capturedOwners(t)
	c := &client.Client{Host: "http://test-host", Token: "tok"}

	diags := setOwnersFromDir(context.Background(), c, client.OwnerResourceChart, root, "charts/", nil,
		int64Set(t, 2, 1), types.SetNull(types.Int64Type))
	require.Empty(t, diags)
	assert.Equal(t, []interface{}{float64(1), float64(40), float64(2)}, *owners)
}

func TestSetOwnersFromDir_RemovesOnlyDroppedFromList(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	// previous list {1, 2}, new list {1}: 2 is removed, 40 (never in the list) stays
	root := chartDir(t, `[{"id": 1}, {"id": 2}, {"id": 40}]`)
	owners := capturedOwners(t)
	c := &client.Client{Host: "http://test-host", Token: "tok"}

	diags := setOwnersFromDir(context.Background(), c, client.OwnerResourceChart, root, "charts/", nil,
		int64Set(t, 1), int64Set(t, 1, 2))
	require.Empty(t, diags)
	assert.Equal(t, []interface{}{float64(1), float64(40)}, *owners)
}

func TestSetOwnersFromDir_UnchangedSendsNoPut(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	root := chartDir(t, `[{"id": 40}, {"id": 1}, {"id": 2}]`)
	c := &client.Client{Host: "http://test-host", Token: "tok"}

	diags := setOwnersFromDir(context.Background(), c, client.OwnerResourceChart, root, "charts/", nil,
		int64Set(t, 1, 2), int64Set(t, 1, 2))
	require.Empty(t, diags)
	assert.Equal(t, 0, httpmock.GetCallCountInfo()["PUT http://test-host/api/v1/chart/11"])
}

func TestSetOwnersFromDir_NotSetDoesNothing(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	root := setupTestExportDir(t)
	c := &client.Client{Host: "http://test-host", Token: "tok"}

	diags := setOwnersFromDir(context.Background(), c, client.OwnerResourceDataset, root, "datasets/", nil,
		types.SetNull(types.Int64Type), int64Set(t, 1))
	require.Empty(t, diags)
	assert.Equal(t, 0, httpmock.GetTotalCallCount())
}

func TestSetOwnersFromDir_ObjectMissing(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	root := setupTestExportDir(t)
	c := &client.Client{Host: "http://test-host", Token: "tok"}
	httpmock.RegisterResponder(http.MethodGet, `=~^http://test-host/api/v1/dataset/\?q=`,
		httpmock.NewStringResponder(200, `{"result": []}`))

	diags := setOwnersFromDir(context.Background(), c, client.OwnerResourceDataset, root, "datasets/", nil,
		int64Set(t, 1), types.SetNull(types.Int64Type))
	require.False(t, diags.HasError(), "%v", diags)
	require.Len(t, diags.Warnings(), 1)
	assert.Equal(t, "Owners not set on datasets missing from Superset", diags.Warnings()[0].Summary())
	assert.Contains(t, diags.Warnings()[0].Detail(), "aaaa-1111, bbbb-2222")
	assert.Equal(t, 0, httpmock.GetCallCountInfo()["PUT =~^http://test-host/api/v1/dataset/"])
}

func TestSetOwnersFromDir_DashboardMissing(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	// the dashboard lookup answers ErrNotFound instead of 0
	root := setupTestExportDir(t)
	c := &client.Client{Host: "http://test-host", Token: "tok"}
	httpmock.RegisterResponder(http.MethodGet, `=~^http://test-host/api/v1/dashboard/\?q=`,
		httpmock.NewStringResponder(200, `{"result": []}`))

	diags := setOwnersFromDir(context.Background(), c, client.OwnerResourceDashboard, root, "dashboards/", nil,
		int64Set(t, 1), types.SetNull(types.Int64Type))
	require.False(t, diags.HasError(), "%v", diags)
	require.Len(t, diags.Warnings(), 1)
	assert.Contains(t, diags.Warnings()[0].Detail(), "dash-uuid-1")
}

func TestSetOwnersFromDir_MissingObjectDoesNotStopOthers(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	// chart c-1 is in Superset, chart c-2 was deleted there
	root := chartDir(t, `[{"id": 40}]`)
	require.NoError(t, os.WriteFile(filepath.Join(root, "charts", "b.yaml"), []byte("slice_name: B\nuuid: c-2\n"), 0644))
	httpmock.RegisterResponder("GET", `=~^http://test-host/api/v1/chart/\?q=`, func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.RawQuery, "c-2") {
			return httpmock.NewStringResponse(200, `{"result": []}`), nil
		}
		return httpmock.NewStringResponse(200, `{"result": [{"id": 11}]}`), nil
	})
	owners := capturedOwners(t)
	c := &client.Client{Host: "http://test-host", Token: "tok"}

	diags := setOwnersFromDir(context.Background(), c, client.OwnerResourceChart, root, "charts/", nil,
		int64Set(t, 1), types.SetNull(types.Int64Type))
	require.False(t, diags.HasError(), "%v", diags)
	require.Len(t, diags.Warnings(), 1)
	assert.Contains(t, diags.Warnings()[0].Detail(), "c-2")
	assert.Equal(t, []interface{}{float64(40), float64(1)}, *owners)
}

func TestSetOwnersFromDir_ErrorIsReported(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	root := chartDir(t, `[]`)
	httpmock.RegisterResponder("PUT", "http://test-host/api/v1/chart/11",
		httpmock.NewStringResponder(403, `{"message": "Forbidden"}`))
	c := &client.Client{Host: "http://test-host", Token: "tok"}

	diags := setOwnersFromDir(context.Background(), c, client.OwnerResourceChart, root, "charts/", nil,
		int64Set(t, 1), types.SetNull(types.Int64Type))
	require.True(t, diags.HasError())
	assert.Equal(t, "Failed to set chart owners", diags.Errors()[0].Summary())
	assert.Contains(t, diags.Errors()[0].Detail(), "status code: 403")
}
