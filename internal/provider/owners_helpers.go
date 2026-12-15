// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"terraform-provider-superset/internal/client"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

// ownersSchemaAttribute is the shared `owners` attribute of the *_import resources.
func ownersSchemaAttribute(objects string) schema.SetAttribute {
	return schema.SetAttribute{
		Description: fmt.Sprintf("Superset user IDs to add to the owners of every %s in source_dir, "+
			"after every import and whenever the set changes. Owners added outside Terraform are kept. "+
			"An ID removed from the set is removed from the owners at the next apply. "+
			"Include the user the provider logs in as: Superset adds the importing user to the owners on every import. "+
			"A %s that is not in Superset, for example one deleted there, is skipped with a warning. "+
			"Give the same owners to every resource that imports the same %s: "+
			"an ID removed from one set is removed even if another set still has it. "+
			"Omit to leave owners unchanged.", objects, objects, objects),
		Optional:    true,
		ElementType: types.Int64Type,
	}
}

// ownerIDsFromSet reads the configured owners. ok is false when owners is not set.
func ownerIDsFromSet(ctx context.Context, owners types.Set) (ids []int64, ok bool, err error) {
	if owners.IsNull() || owners.IsUnknown() {
		return nil, false, nil
	}
	if diags := owners.ElementsAs(ctx, &ids, false); diags.HasError() {
		return nil, false, fmt.Errorf("reading owners")
	}
	if len(ids) == 0 {
		return nil, false, fmt.Errorf("owners must not be empty: omit it to leave owners unchanged")
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids, true, nil
}

// lookupIDByUUID returns the ID of the object with this uuid, or 0 if Superset has none.
func lookupIDByUUID(c *client.Client, kind client.OwnerResource, uuid string) (int64, error) {
	switch kind {
	case client.OwnerResourceDataset:
		return c.GetDatasetIDByUUID(uuid)
	case client.OwnerResourceChart:
		return c.GetChartIDByUUID(uuid)
	case client.OwnerResourceDashboard:
		id, err := c.GetDashboardIDByUUID(uuid)
		if errors.Is(err, client.ErrNotFound) {
			return 0, nil
		}
		return id, err
	}
	return 0, fmt.Errorf("unsupported object type %q", kind)
}

// setOwnersFromDir adds the configured owners to every object of one type found in sourceDir/prefix
// and removes the owners that were in the previous set but are not in the configured one.
// Owners that were never in the set are kept. It does nothing when owners is not set.
// Objects that are not in Superset are skipped with a warning.
func setOwnersFromDir(ctx context.Context, c *client.Client, kind client.OwnerResource, sourceDir, prefix string,
	skipPatterns []*regexp.Regexp, owners, previous types.Set) diag.Diagnostics {
	var diags diag.Diagnostics
	missing, err := mergeOwnersFromDir(ctx, c, kind, sourceDir, prefix, skipPatterns, owners, previous)
	if err != nil {
		diags.AddError(fmt.Sprintf("Failed to set %s owners", kind), err.Error())
	}
	if len(missing) > 0 {
		diags.AddWarning(fmt.Sprintf("Owners not set on %ss missing from Superset", kind),
			fmt.Sprintf("No %s with these uuids from %s is in Superset, so their owners were not set: %s. "+
				"Superset skips an object at import when the export lacks an object it depends on. "+
				"An object deleted in Superset comes back at the next import, when the files in source_dir change.",
				kind, filepath.Join(sourceDir, prefix), strings.Join(missing, ", ")))
	}
	return diags
}

// mergeOwnersFromDir does the work of setOwnersFromDir. It returns the uuids of the objects
// that are not in Superset.
func mergeOwnersFromDir(ctx context.Context, c *client.Client, kind client.OwnerResource, sourceDir, prefix string,
	skipPatterns []*regexp.Regexp, owners, previous types.Set) ([]string, error) {
	ids, ok, err := ownerIDsFromSet(ctx, owners)
	if err != nil || !ok {
		return nil, err
	}
	var remove []int64
	if !previous.IsNull() && !previous.IsUnknown() {
		var previousIDs []int64
		if diags := previous.ElementsAs(ctx, &previousIDs, false); diags.HasError() {
			return nil, fmt.Errorf("reading previous owners")
		}
		remove = client.ExceptIDs(previousIDs, ids)
	}

	uuids, err := readUUIDsFromDir(sourceDir, prefix, skipPatterns)
	if err != nil {
		return nil, fmt.Errorf("reading %s UUIDs from %s: %w", kind, sourceDir, err)
	}

	var missing []string
	for _, uuid := range uuids {
		objectID, err := lookupIDByUUID(c, kind, uuid)
		if err != nil {
			return missing, fmt.Errorf("looking up %s %s: %w", kind, uuid, err)
		}
		if objectID == 0 {
			missing = append(missing, uuid)
			continue
		}
		added, removed, err := c.MergeOwners(kind, objectID, ids, remove)
		if err != nil {
			return missing, err
		}
		if len(added) > 0 || len(removed) > 0 {
			tflog.Info(ctx, fmt.Sprintf("Owners of %s %d (uuid %s): added %v, removed %v", kind, objectID, uuid, added, removed))
		}
	}
	return missing, nil
}
